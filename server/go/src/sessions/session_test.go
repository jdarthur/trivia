package sessions

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jdarthur/trivia/common"
	"github.com/jdarthur/trivia/models"
	"github.com/jdarthur/trivia/questions"
	"github.com/jdarthur/trivia/store"
)

// These tests exercise the session-port logic (#76) directly: scoring runs in
// a transaction over session_question / answer / session_score, the scoreboard
// is built from session_score + session_player, and wagers / answers read the
// answer table.

func openSessionTestDB(t *testing.T) *Env {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "trivia.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	return &Env{Db: db}
}

func createQuestion(t *testing.T, env *Env, text, answer, category string) string {
	t.Helper()
	// categories are a root model now (ticket #179); a question's category
	// field carries the category's ID
	var categoryId string
	if category != "" {
		id, _, err := common.Create((*common.Env)(env), common.CategoryTable,
			&models.Category{Name: category})
		if err != nil {
			t.Fatal(err)
		}
		categoryId = id
	}
	id, _, err := common.Create((*common.Env)(env), common.QuestionTable,
		&models.Question{Question: text, Answer: answer, Category: categoryId})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func createPlayer(t *testing.T, env *Env, teamName string) models.PlayerId {
	t.Helper()
	id, _, err := common.Create((*common.Env)(env), common.PlayerTable, &models.Player{TeamName: teamName})
	if err != nil {
		t.Fatal(err)
	}
	return models.PlayerId(id)
}

// setPlayer marks the gin context's caller as player — the same value
// common.WithPlayer would set from the token header. Direct-handler tests use
// this to authenticate the caller the way production middleware does.
func setPlayer(c *gin.Context, player models.PlayerId) {
	c.Set(common.PLAYER_ID, string(player))
}

// newScoredFixture builds a session with one round of two questions (wagers
// 100 and 200), two players, the (0,0) snapshot set, and one answer per
// player for question 0 (player 1 wagers 100, player 2 wagers 200).
func newScoredFixture(t *testing.T, env *Env) (session models.Session, p1 models.PlayerId, p2 models.PlayerId) {
	t.Helper()

	q1 := createQuestion(t, env, "q1?", "a1", "Cat A")
	q2 := createQuestion(t, env, "q2?", "a2", "Cat B")
	round := models.Round{Name: "R", Questions: []string{q1, q2}, Wagers: []int{100, 200}}
	roundId, _, err := common.Create((*common.Env)(env), common.RoundTable, &round)
	if err != nil {
		t.Fatal(err)
	}
	game := models.Game{Name: "G", Rounds: []string{roundId}, RoundNames: map[string]string{roundId: "R"}}
	gameId, _, err := common.Create((*common.Env)(env), common.GameTable, &game)
	if err != nil {
		t.Fatal(err)
	}

	mod := createPlayer(t, env, "mod")
	p1 = createPlayer(t, env, "team-1")
	p2 = createPlayer(t, env, "team-2")

	sessionId, _, err := common.Create((*common.Env)(env), common.SessionTable,
		&models.Session{Name: "S", GameId: gameId, Moderator: mod})
	if err != nil {
		t.Fatal(err)
	}
	// CreateSession bumps the state token right after inserting, which creates
	// the session_state row the scoring transaction upserts.
	if err := common.IncrementState((*common.Env)(env), sessionId); err != nil {
		t.Fatal(err)
	}
	for _, p := range []models.PlayerId{p1, p2} {
		if err := common.Push((*common.Env)(env), common.SessionTable, sessionId, models.Players, p); err != nil {
			t.Fatal(err)
		}
	}

	if err := common.GetOne((*common.Env)(env), common.SessionTable, sessionId, &session); err != nil {
		t.Fatal(err)
	}
	if err := _setCurrentRound(env, &session, 0, 0); err != nil {
		t.Fatal(err)
	}

	answer := func(player models.PlayerId, wager int) {
		w := wager
		r := 0
		q := 0
		if _, _, err := common.Create((*common.Env)(env), common.AnswerTable, &models.Answer{
			SessionId: sessionId, RoundIndex: &r, QuestionIndex: &q, PlayerId: player,
			Answer: "guess", Wager: float64(w),
		}); err != nil {
			t.Fatal(err)
		}
	}
	answer(p1, 100)
	answer(p2, 200)

	if err := common.GetOne((*common.Env)(env), common.SessionTable, sessionId, &session); err != nil {
		t.Fatal(err)
	}
	return session, p1, p2
}

func scoreRequest(p1 models.PlayerId, p2 models.PlayerId) models.ScoreRequest {
	return models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true},
			p2: {Correct: false},
		},
	}
}

func TestScoreQuestionWritesAnswersScoresAndState(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	stateBefore, err := common.GetState((*common.Env)(env), session.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := scoreQuestionTx(env, session, scoreRequest(p1, p2), 0, 0); err != nil {
		t.Fatal(err)
	}

	// answers carry the correct flag and awarded points
	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 100 {
		t.Fatalf("player 1 answer = %+v, want correct with 100 points", got[p1])
	}
	if got[p2].Correct || got[p2].PointsAwarded != 0 {
		t.Fatalf("player 2 answer = %+v, want incorrect with 0 points", got[p2])
	}

	// session_score holds the round totals
	var roundTotal float64
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p1)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != 100 {
		t.Fatalf("player 1 round total = %v, want 100", roundTotal)
	}
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p2)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != 0 {
		t.Fatalf("player 2 round total = %v, want 0", roundTotal)
	}

	// the snapshot is marked scored and the state token moved in the same commit
	snapshot, err := sessionQuestionSnapshot(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Scored {
		t.Error("question not marked scored")
	}
	stateAfter, err := common.GetState((*common.Env)(env), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stateBefore == stateAfter {
		t.Error("state token did not change on scoring")
	}

	// a rescore adjusts the round total instead of doubling it
	override := 50.0
	rescore := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true, ScoreOverride: &override},
			p2: {Correct: false},
		},
	}
	if err := scoreQuestionTx(env, session, rescore, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p1)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != 50 {
		t.Fatalf("player 1 round total after rescore = %v, want 50", roundTotal)
	}
}

// newMoneyballFixture builds the standard scored fixture, then re-answers
// question 0 for p1 with moneyball opted in, so p1's latest answer carries
// use_moneyball (scoring reads the latest answer per player).
func newMoneyballFixture(t *testing.T, env *Env) (session models.Session, p1 models.PlayerId, p2 models.PlayerId) {
	t.Helper()
	session, p1, p2 = newScoredFixture(t, env)
	r, q := 0, 0
	if _, _, err := common.Create((*common.Env)(env), common.AnswerTable, &models.Answer{
		SessionId: session.ID, RoundIndex: &r, QuestionIndex: &q, PlayerId: p1,
		Answer: "guess", Wager: 100, UseMoneyball: true,
	}); err != nil {
		t.Fatal(err)
	}
	return session, p1, p2
}

// scoredAnswersByPlayer returns the latest answer per player for question 0.
func scoredAnswersByPlayer(t *testing.T, env *Env, sessionId string) map[models.PlayerId]models.Answer {
	t.Helper()
	answers, err := latestAnswersForQuestion(env, sessionId, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	return got
}

func TestScoreQuestionMoneyballLoneCorrect(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newMoneyballFixture(t, env)

	// p1 moneyball is the only correct answer -> 2X = 200
	if err := scoreQuestionTx(env, session, scoreRequest(p1, p2), 0, 0); err != nil {
		t.Fatal(err)
	}
	got := scoredAnswersByPlayer(t, env, session.ID)
	if !got[p1].UseMoneyball || got[p1].PointsAwarded != 200 {
		t.Fatalf("player 1 answer = %+v, want moneyball lone correct with 200 points", got[p1])
	}
	if got[p2].PointsAwarded != 0 {
		t.Fatalf("player 2 answer = %+v, want incorrect with 0 points", got[p2])
	}
}

func TestScoreQuestionMoneyballWithOneOtherCorrect(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newMoneyballFixture(t, env)

	// one other player is also correct -> moneyball pays normal points (100)
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true},
			p2: {Correct: true},
		},
	}
	if err := scoreQuestionTx(env, session, request, 0, 0); err != nil {
		t.Fatal(err)
	}
	got := scoredAnswersByPlayer(t, env, session.ID)
	if got[p1].PointsAwarded != 100 {
		t.Fatalf("player 1 answer = %+v, want moneyball with one other correct paying 100", got[p1])
	}
	if got[p2].PointsAwarded != 200 {
		t.Fatalf("player 2 answer = %+v, want correct with 200 points", got[p2])
	}
}

func TestScoreQuestionMoneyballTwoOthersCorrect(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newMoneyballFixture(t, env)

	// two other players correct -> moneyball pays 0 even though p1 is right
	p3 := createPlayer(t, env, "team-3")
	if err := common.Push((*common.Env)(env), common.SessionTable, session.ID, models.Players, p3); err != nil {
		t.Fatal(err)
	}
	r, q := 0, 0
	if _, _, err := common.Create((*common.Env)(env), common.AnswerTable, &models.Answer{
		SessionId: session.ID, RoundIndex: &r, QuestionIndex: &q, PlayerId: p3,
		Answer: "guess", Wager: 300,
	}); err != nil {
		t.Fatal(err)
	}
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true},
			p2: {Correct: true},
			p3: {Correct: true},
		},
	}
	if err := scoreQuestionTx(env, session, request, 0, 0); err != nil {
		t.Fatal(err)
	}
	got := scoredAnswersByPlayer(t, env, session.ID)
	if got[p1].PointsAwarded != 0 {
		t.Fatalf("player 1 answer = %+v, want moneyball with two others correct paying 0", got[p1])
	}
	if got[p2].PointsAwarded != 200 || got[p3].PointsAwarded != 300 {
		t.Fatalf("other players not scored normally: p2 = %+v, p3 = %+v", got[p2], got[p3])
	}
}

func TestScoreQuestionMoneyballIncorrect(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newMoneyballFixture(t, env)

	// moneyball answer wrong -> -1X = -100
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: false},
			p2: {Correct: true},
		},
	}
	if err := scoreQuestionTx(env, session, request, 0, 0); err != nil {
		t.Fatal(err)
	}
	got := scoredAnswersByPlayer(t, env, session.ID)
	if got[p1].PointsAwarded != -100 {
		t.Fatalf("player 1 answer = %+v, want moneyball incorrect paying -100", got[p1])
	}

	// the round total reflects the negative award
	var roundTotal float64
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p1)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != -100 {
		t.Fatalf("player 1 round total = %v, want -100", roundTotal)
	}
}

func TestScoreQuestionMoneyballIgnoresOverride(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newMoneyballFixture(t, env)

	// the mod must not be able to mis-award a moneyball answer: the override
	// is ignored and the formula (lone correct -> 2X) applies
	override := 999.0
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true, ScoreOverride: &override},
			p2: {Correct: false},
		},
	}
	if err := scoreQuestionTx(env, session, request, 0, 0); err != nil {
		t.Fatal(err)
	}
	got := scoredAnswersByPlayer(t, env, session.ID)
	if got[p1].PointsAwarded != 200 {
		t.Fatalf("player 1 answer = %+v, want moneyball lone correct 200 despite override 999", got[p1])
	}
}

func TestScoreQuestionMoneyballRescoreRecomputes(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newMoneyballFixture(t, env)

	// first score: p1 moneyball lone correct -> 200
	if err := scoreQuestionTx(env, session, scoreRequest(p1, p2), 0, 0); err != nil {
		t.Fatal(err)
	}

	// rescore with p2 also correct -> moneyball now pays normal points, and the
	// round total is adjusted (200 -> 100) instead of accumulating
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true},
			p2: {Correct: true},
		},
	}
	if err := scoreQuestionTx(env, session, request, 0, 0); err != nil {
		t.Fatal(err)
	}
	got := scoredAnswersByPlayer(t, env, session.ID)
	if got[p1].PointsAwarded != 100 {
		t.Fatalf("player 1 answer after rescore = %+v, want 100", got[p1])
	}
	var roundTotal float64
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p1)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != 100 {
		t.Fatalf("player 1 round total after rescore = %v, want 100", roundTotal)
	}
}

func TestScoreQuestionRollsBackOnMissingAnswer(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	stateBefore, err := common.GetState((*common.Env)(env), session.ID)
	if err != nil {
		t.Fatal(err)
	}

	// p3 never answered: scoring must fail and change nothing
	p3 := createPlayer(t, env, "team-3")
	if err := common.Push((*common.Env)(env), common.SessionTable, session.ID, models.Players, p3); err != nil {
		t.Fatal(err)
	}
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true},
			p2: {Correct: false},
			p3: {Correct: false},
		},
	}
	if err := scoreQuestionTx(env, session, request, 0, 0); err == nil {
		t.Fatal("expected IllegalScoreError for unanswered player")
	} else if _, ok := err.(IllegalScoreError); !ok {
		t.Fatalf("expected IllegalScoreError, got %T: %v", err, err)
	}

	// nothing was written: answers unscored, no session_score rows, snapshot
	// not scored, state unchanged
	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range answers {
		if a.Correct || a.PointsAwarded != 0 {
			t.Fatalf("answer %s was written despite rollback: %+v", a.ID, a)
		}
	}
	var n int
	if err := env.Db.QueryRow(`SELECT count(*) FROM session_score WHERE session_id = ?`, session.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("session_score rows written despite rollback: %d", n)
	}
	snapshot, err := sessionQuestionSnapshot(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Scored {
		t.Error("snapshot marked scored despite rollback")
	}
	stateAfter, err := common.GetState((*common.Env)(env), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stateBefore != stateAfter {
		t.Error("state token changed despite rollback")
	}
}

// Scoring is serialized by BEGIN IMMEDIATE: two concurrent scorers cannot
// interleave, so the final state is exactly one scorer's full outcome — the
// round total always equals the last-written answer's points, never a mix.
func TestConcurrentScoringSerializes(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	override := 75.0
	scorerA := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true},
			p2: {Correct: false},
		},
	}
	scorerB := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true, ScoreOverride: &override},
			p2: {Correct: true},
		},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, request := range []models.ScoreRequest{scorerA, scorerB} {
		wg.Add(1)
		go func(request models.ScoreRequest) {
			defer wg.Done()
			if err := scoreQuestionTx(env, session, request, 0, 0); err != nil {
				errCh <- err
			}
		}(request)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}

	// whichever scorer committed last, the round totals must equal that
	// scorer's outcome exactly (never a blend of the two)
	var roundTotal float64
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p1)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != got[p1].PointsAwarded {
		t.Fatalf("player 1 round total %v != last answer points %v", roundTotal, got[p1].PointsAwarded)
	}
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p2)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != got[p2].PointsAwarded {
		t.Fatalf("player 2 round total %v != last answer points %v", roundTotal, got[p2].PointsAwarded)
	}
	if roundTotal != 0 && roundTotal != 200 {
		t.Fatalf("player 2 round total %v, want exactly one scorer's outcome (0 or 200)", roundTotal)
	}
}

func TestScoreboardFromSessionScore(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	// before scoring: every player present with an empty score list
	board, err := getSessionScoreboard(env, session.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Scores) != 2 {
		t.Fatalf("scoreboard has %d entries, want 2: %+v", len(board.Scores), board.Scores)
	}
	for _, s := range board.Scores {
		if len(s.Score) != 0 {
			t.Fatalf("expected empty score before scoring: %+v", s)
		}
	}

	if err := scoreQuestionTx(env, session, scoreRequest(p1, p2), 0, 0); err != nil {
		t.Fatal(err)
	}

	// a non-mod caller only sees their own player_id
	board, err = getSessionScoreboard(env, session.ID, string(p1))
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Scores) != 2 {
		t.Fatalf("scoreboard has %d entries, want 2: %+v", len(board.Scores), board.Scores)
	}
	byTeam := map[string]models.PlayerScore{}
	for _, s := range board.Scores {
		byTeam[s.TeamName] = s
	}
	if got := byTeam["team-1"].Score; len(got) != 1 || got[0] != 100 {
		t.Fatalf("team-1 score = %v, want [100]", got)
	}
	if got := byTeam["team-2"].Score; len(got) != 1 || got[0] != 0 {
		t.Fatalf("team-2 score = %v, want [0]", got)
	}
	if byTeam["team-1"].PlayerId != p1 {
		t.Fatalf("caller's player_id not exposed: %+v", byTeam["team-1"])
	}
	if byTeam["team-2"].PlayerId != "" {
		t.Fatalf("other player's id leaked: %+v", byTeam["team-2"])
	}
}

func TestAnswersUnscoredAndScored(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	// unscored view derives team/answered from session_player + answer table
	unscored, err := getAnswersUnscored(env, session, 0, 0, p1)
	if err != nil {
		t.Fatal(err)
	}
	if len(unscored.Answers) != 2 {
		t.Fatalf("unscored answers = %+v, want 2 teams", unscored.Answers)
	}
	byTeam := map[string]models.AnswerUnscored{}
	for _, a := range unscored.Answers {
		byTeam[a.TeamName] = a
	}
	if !byTeam["team-1"].Answered || !byTeam["team-2"].Answered {
		t.Fatalf("answered flags = %+v", unscored.Answers)
	}
	if byTeam["team-1"].PlayerId != p1 {
		t.Fatalf("caller player_id not exposed: %+v", byTeam["team-1"])
	}
	if byTeam["team-2"].PlayerId != "" {
		t.Fatalf("other player's id leaked: %+v", byTeam["team-2"])
	}

	// a team that has not answered shows answered=false
	var third models.PlayerId = createPlayer(t, env, "team-3")
	if err := common.Push((*common.Env)(env), common.SessionTable, session.ID, models.Players, third); err != nil {
		t.Fatal(err)
	}
	var session2 models.Session
	if err := common.GetOne((*common.Env)(env), common.SessionTable, session.ID, &session2); err != nil {
		t.Fatal(err)
	}
	unscored, err = getAnswersUnscored(env, session2, 0, 0, p1)
	if err != nil {
		t.Fatal(err)
	}
	if len(unscored.Answers) != 3 {
		t.Fatalf("unscored answers = %+v, want 3 teams", unscored.Answers)
	}
	for _, a := range unscored.Answers {
		if a.TeamName == "team-3" && a.Answered {
			t.Fatal("team-3 should show unanswered")
		}
	}

	// team-3 answers, then scoring covers everyone in the session
	r := 0
	q := 0
	if _, _, err := common.Create((*common.Env)(env), common.AnswerTable, &models.Answer{
		SessionId: session.ID, RoundIndex: &r, QuestionIndex: &q, PlayerId: third,
		Answer: "guess", Wager: 100,
	}); err != nil {
		t.Fatal(err)
	}

	// scored view returns the awarded points per team
	if err := scoreQuestionTx(env, session2, models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1:    {Correct: true},
			p2:    {Correct: false},
			third: {Correct: false},
		},
	}, 0, 0); err != nil {
		t.Fatal(err)
	}
	scored, err := getAnswersScored(env, session2, 0, 0, p1)
	if err != nil {
		t.Fatal(err)
	}
	if !scored.Scored {
		t.Fatal("scored flag not set")
	}
	byTeam2 := map[string]models.ScoredTeam{}
	for _, a := range scored.Answers {
		byTeam2[a.TeamName] = a
	}
	if len(byTeam2["team-1"].Answers) != 1 || byTeam2["team-1"].Answers[0].PointsAwarded != 100 {
		t.Fatalf("team-1 scored answers = %+v", byTeam2["team-1"].Answers)
	}
	if len(byTeam2["team-3"].Answers) != 1 || byTeam2["team-3"].Answers[0].PointsAwarded != 0 {
		t.Fatalf("team-3 scored answers = %+v", byTeam2["team-3"].Answers)
	}
}

// createStartableGame builds a question → round → game chain that passes
// gameIsStartable, the prerequisite for the CreateSession handler.
func createStartableGame(t *testing.T, env *Env) string {
	t.Helper()
	q := createQuestion(t, env, "q?", "a", "Cat A")
	round := models.Round{Name: "R", Questions: []string{q}, Wagers: []int{100}}
	roundId, _, err := common.Create((*common.Env)(env), common.RoundTable, &round)
	if err != nil {
		t.Fatal(err)
	}
	game := models.Game{Name: "G", Rounds: []string{roundId}, RoundNames: map[string]string{roundId: "R"}}
	gameId, _, err := common.Create((*common.Env)(env), common.GameTable, &game)
	if err != nil {
		t.Fatal(err)
	}
	return gameId
}

// The CreateSession handler is the real entry point for a new game: it
// validates the game, creates the moderator player, inserts the session, and
// bumps the state token so session_state exists from the very first moment.
func TestCreateSessionHandlerBumpsStateToken(t *testing.T) {
	env := openSessionTestDB(t)
	gameId := createStartableGame(t, env)

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body, err := json.Marshal(map[string]string{"name": "S", "game_id": gameId})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	env.CreateSession(c)

	if c.IsAborted() {
		t.Fatalf("CreateSession aborted with %d: %s", recorder.Code, recorder.Body.String())
	}
	var created struct {
		ID        string `json:"id"`
		Moderator string `json:"mod"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
		t.Fatalf("bad create response %q: %v", recorder.Body.String(), err)
	}
	if created.ID == "" {
		t.Fatalf("session created without id: %s", recorder.Body.String())
	}
	if created.Moderator == "" {
		t.Fatalf("session created without moderator: %s", recorder.Body.String())
	}
	var mod models.Player
	if err := common.GetOne((*common.Env)(env), common.PlayerTable, created.Moderator, &mod); err != nil {
		t.Fatalf("moderator player missing: %v", err)
	}

	// creation must leave a session_state row behind
	state1, err := common.GetState((*common.Env)(env), created.ID)
	if err != nil {
		t.Fatalf("no state token after creation: %v", err)
	}
	if state1 == "" {
		t.Fatal("expected a non-empty state token after creation")
	}

	// incrementing the token yields a new uuid, not the same one
	if err := common.IncrementState((*common.Env)(env), created.ID); err != nil {
		t.Fatal(err)
	}
	state2, err := common.GetState((*common.Env)(env), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state1 == state2 {
		t.Fatalf("state token did not change on increment: %q", state1)
	}
}

// GetSessionState long-polls until the stored token differs from the caller's
// `current`; with a stale `current` it should return the new token at once.
func TestGetSessionStateHandlerReturnsNewToken(t *testing.T) {
	env := openSessionTestDB(t)
	gameId := createStartableGame(t, env)

	// create a real session through the handler
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body, err := json.Marshal(map[string]string{"name": "S", "game_id": gameId})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	env.CreateSession(c)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
		t.Fatalf("bad create response %q: %v", recorder.Body.String(), err)
	}

	old, err := common.GetState((*common.Env)(env), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := common.IncrementState((*common.Env)(env), created.ID); err != nil {
		t.Fatal(err)
	}

	recorder = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: created.ID}}
	c.Request = httptest.NewRequest(http.MethodGet,
		"/gameplay/session/"+created.ID+"/state?current="+old, nil)

	env.GetSessionState(c)

	if c.IsAborted() {
		t.Fatalf("GetSessionState aborted: %s", recorder.Body.String())
	}
	var resp struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad state response %q: %v", recorder.Body.String(), err)
	}
	got, err := common.GetState((*common.Env)(env), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != got {
		t.Fatalf("handler returned state %q, want current %q", resp.State, got)
	}
	if resp.State == old {
		t.Fatalf("handler returned the stale token %q instead of the new one", resp.State)
	}
}

// A poll that carries no `current` is throttled so a client that never sends
// one cannot hot-loop the endpoint — except in dev mode, where the flat 3s on
// the first poll of every gameplay page is the e2e suite's biggest single cost.
func TestGetSessionStateFirstPollThrottleSkippedInDevMode(t *testing.T) {
	env := openSessionTestDB(t)
	gameId := createStartableGame(t, env)

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	body, err := json.Marshal(map[string]string{"name": "S", "game_id": gameId})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	env.CreateSession(c)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
		t.Fatalf("bad create response %q: %v", recorder.Body.String(), err)
	}

	previous := common.DevMode
	common.DevMode = true
	t.Cleanup(func() { common.DevMode = previous })

	recorder = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: created.ID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/gameplay/session/"+created.ID+"/state?current=", nil)

	start := time.Now()
	env.GetSessionState(c)
	elapsed := time.Since(start)

	if c.IsAborted() {
		t.Fatalf("GetSessionState aborted: %s", recorder.Body.String())
	}
	// Well under the throttle, but loose enough not to flake on a slow box.
	if elapsed >= firstPollThrottle {
		t.Fatalf("first poll took %s in dev mode, want less than the %s throttle", elapsed, firstPollThrottle)
	}
}

func TestGetWagersDeductsUsedWagers(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	// before the question is scored, both wagers are available
	wagers, err := getWagers(env, session, 0, p1)
	if err != nil {
		t.Fatal(err)
	}
	if len(wagers) != 2 || wagers[0] != 100 || wagers[1] != 200 {
		t.Fatalf("available wagers = %v, want [100 200]", wagers)
	}

	// after scoring, the player's used wager (100) is no longer available
	if err := scoreQuestionTx(env, session, scoreRequest(p1, p2), 0, 0); err != nil {
		t.Fatal(err)
	}
	var session2 models.Session
	if err := common.GetOne((*common.Env)(env), common.SessionTable, session.ID, &session2); err != nil {
		t.Fatal(err)
	}
	wagers, err = getWagers(env, session2, 0, p1)
	if err != nil {
		t.Fatal(err)
	}
	if len(wagers) != 1 || wagers[0] != 200 {
		t.Fatalf("available wagers after scoring = %v, want [200]", wagers)
	}
}

// TestGetWagersIgnoresFractionalUsedWager verifies ticket #311: a fractional
// wager stored on a scored answer (an ordering free bet, or a risky-wager
// half-step bet from #295) neither breaks the scan nor consumes a pool entry —
// only an exact integer wager is deducted from the round's wager list.
func TestGetWagersIgnoresFractionalUsedWager(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	if err := scoreQuestionTx(env, session, scoreRequest(p1, p2), 0, 0); err != nil {
		t.Fatal(err)
	}

	// p1's latest answer on the scored question bet 100; make it fractional
	// the way an ordering free bet / risky-wager half-step bet would.
	if _, err := env.Db.Exec(`UPDATE answer SET wager = 7.5
		WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)); err != nil {
		t.Fatal(err)
	}

	var session2 models.Session
	if err := common.GetOne((*common.Env)(env), common.SessionTable, session.ID, &session2); err != nil {
		t.Fatal(err)
	}
	wagers, err := getWagers(env, session2, 0, p1)
	if err != nil {
		t.Fatalf("getWagers with a fractional used wager: %v", err)
	}
	if len(wagers) != 2 || wagers[0] != 100 || wagers[1] != 200 {
		t.Fatalf("available wagers with fractional used wager = %v, want [100 200]", wagers)
	}

	// an integral used wager is still deducted
	if _, err := env.Db.Exec(`UPDATE answer SET wager = 100
		WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)); err != nil {
		t.Fatal(err)
	}
	wagers, err = getWagers(env, session2, 0, p1)
	if err != nil {
		t.Fatal(err)
	}
	if len(wagers) != 1 || wagers[0] != 200 {
		t.Fatalf("available wagers with integral used wager = %v, want [200]", wagers)
	}
}

// StartSession must persist current_round / current_question to the session row
// (not just the session_question snapshot), otherwise getCurrentQuestion sees
// nil pointers and returns an empty question. Regression test for ticket #109:
// the SQLite port advanced the in-memory pointers without a common.Set, leaving
// the columns NULL so the active game never showed the question.
func TestStartSessionPersistsCurrentQuestion(t *testing.T) {
	env := openSessionTestDB(t)
	gameId := createStartableGame(t, env)

	gin.SetMode(gin.TestMode)

	// create the session through the handler (captures the mod player id)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body, err := json.Marshal(map[string]string{"name": "S", "game_id": gameId})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	env.CreateSession(c)
	if c.IsAborted() {
		t.Fatalf("CreateSession aborted with %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID  string `json:"id"`
		Mod string `json:"mod"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("bad create response %q: %v", rec.Body.String(), err)
	}

	// start the session as the mod
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Params = gin.Params{{Key: "id", Value: created.ID}}
	startBody, err := json.Marshal(map[string]string{"player_id": created.Mod})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+created.ID+"/start", bytes.NewReader(startBody))
	c.Request.Header.Set("Content-Type", "application/json")
	env.StartSession(c)
	if c.IsAborted() {
		t.Fatalf("StartSession aborted with %d: %s", rec.Code, rec.Body.String())
	}

	// current_round / current_question must be persisted on the session row
	var reloaded models.Session
	if err := common.GetOne((*common.Env)(env), common.SessionTable, created.ID, &reloaded); err != nil {
		t.Fatal(err)
	}
	if !reloaded.Started {
		t.Fatal("session not marked started")
	}
	if reloaded.CurrentRound == nil || *reloaded.CurrentRound != 0 {
		t.Fatalf("current_round not persisted, got %v", reloaded.CurrentRound)
	}
	if reloaded.CurrentQuestion == nil || *reloaded.CurrentQuestion != 0 {
		t.Fatalf("current_question not persisted, got %v", reloaded.CurrentQuestion)
	}

	// getCurrentQuestion returns the question text and, for the mod, the answer
	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Params = gin.Params{{Key: "id", Value: created.ID}}
	c.Request = httptest.NewRequest(http.MethodGet,
		"/gameplay/session/"+created.ID+"/current-question", nil)
	setPlayer(c, models.PlayerId(created.Mod))
	env.GetCurrentQuestion(c)
	var q struct {
		Question string `json:"question"`
		Answer   string `json:"answer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatalf("bad current-question response %q: %v", rec.Body.String(), err)
	}
	if q.Question == "" {
		t.Fatalf("current question text is empty: %s", rec.Body.String())
	}
	if q.Answer == "" {
		t.Fatalf("mod should see the answer: %s", rec.Body.String())
	}
}

// ---- inactivate a player mid-game (ticket #5) ----

// deactivate flips a player's session_player.active flag to 0 directly.
func deactivate(t *testing.T, env *Env, sessionId string, player models.PlayerId) {
	t.Helper()
	if _, err := env.Db.Exec(`UPDATE session_player SET active = 0
		WHERE session_id = ? AND player_id = ?`, sessionId, string(player)); err != nil {
		t.Fatal(err)
	}
}

// TestScoreQuestionOmitsInactivePlayer verifies that when an inactive player is
// left out of a ScoreRequest, scoreQuestion succeeds — loadSessionPlayers only
// returns active members, so the requirement loop never demands the inactive
// player's verdict (ticket #5).
func TestScoreQuestionOmitsInactivePlayer(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newScoredFixture(t, env)

	// boot p2; a fresh session read now lists only p1 as a member
	deactivate(t, env, session.ID, p2)
	var session2 models.Session
	if err := common.GetOne((*common.Env)(env), common.SessionTable, session.ID, &session2); err != nil {
		t.Fatal(err)
	}
	if len(session2.Players) != 1 || session2.Players[0] != p1 {
		t.Fatalf("active members = %+v, want [%v]", session2.Players, p1)
	}

	// scoring with only p1 in the request (p2 omitted) must succeed
	request := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{p1: {Correct: true}},
	}
	if err := scoreQuestionTx(env, session2, request, 0, 0); err != nil {
		t.Fatalf("scoring with inactive player omitted failed: %v", err)
	}
	// p1's score was applied
	var roundTotal float64
	if err := env.Db.QueryRow(`SELECT points FROM session_score
		WHERE session_id = ? AND player_id = ? AND round_index = 0`, session.ID, string(p1)).Scan(&roundTotal); err != nil {
		t.Fatal(err)
	}
	if roundTotal != 100 {
		t.Fatalf("player 1 round total = %v, want 100", roundTotal)
	}
}

// TestAnswerRejectsInactivePlayer verifies AnswerQuestion returns
// PlayerInactiveError for an inactive member instead of recording the answer.
func TestAnswerRejectsInactivePlayer(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, _ := newScoredFixture(t, env)

	deactivate(t, env, session.ID, p1)

	// the fixture already recorded one answer for p1; an inactive player must
	// not add any more
	answersBefore := func() int {
		var n int
		if err := env.Db.QueryRow(`SELECT count(*) FROM answer
			WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := answersBefore()

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: session.ID}}
	body, err := json.Marshal(map[string]interface{}{
		"player_id": string(p1), "answer": "guess", "wager": 100,
		"round_id": 0, "question_id": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	setPlayer(c, p1)

	env.AnswerQuestion(c)

	if c.IsAborted() {
		t.Fatalf("AnswerQuestion aborted: %s", recorder.Body.String())
	}
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("AnswerQuestion status = %d, want 400: %s", recorder.Code, recorder.Body.String())
	}
	var resp struct {
		Errors string `json:"errors"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &resp); err != nil {
		t.Fatalf("bad error response %q: %v", recorder.Body.String(), err)
	}
	if resp.Errors == "" {
		t.Fatalf("expected an error, got %s", recorder.Body.String())
	}
	// no new answer row recorded for the inactive player
	if after := answersBefore(); after != before {
		t.Fatalf("inactive player's answer was recorded: %d -> %d rows", before, after)
	}
}

// TestAnswerRejectsNonOneToOneMatching verifies ticket #163: the API rejects a
// matching answer that isn't a complete one-to-one mapping — duplicate right,
// unknown left/right, missing left, malformed JSON — with a 400 and stores
// nothing, while a valid one-to-one answer is accepted.
func TestAnswerRejectsNonOneToOneMatching(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	qid := createMatchingQuestion(t, env, []models.QuestionPair{
		{Left: "a", Right: "1"},
		{Left: "b", Right: "2"},
		{Left: "c", Right: "3"},
	})
	session, p1, _ := newStructuredSession(t, env, qid)

	post := func(answer string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		body, err := json.Marshal(map[string]interface{}{
			"player_id": string(p1), "answer": answer, "wager": 100,
			"round_id": 0, "question_id": 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		setPlayer(c, p1)
		env.AnswerQuestion(c)
		return recorder
	}

	invalid := map[string]string{
		"duplicate right": `{"a":"1","b":"1","c":"3"}`,
		"unknown left":    `{"a":"1","b":"2","d":"3"}`,
		"unknown right":   `{"a":"1","b":"2","c":"9"}`,
		"missing left":    `{"a":"1","b":"2"}`,
		"malformed JSON":  "a->1",
	}
	for name, answer := range invalid {
		rec := post(answer)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Errors string `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: bad error response %q: %v", name, rec.Body.String(), err)
		}
		if resp.Errors == "" {
			t.Errorf("%s: expected an error, got %s", name, rec.Body.String())
		}
	}

	// none of the rejected answers were stored
	var n int
	if err := env.Db.QueryRow(`SELECT count(*) FROM answer
		WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rejected matching answers were stored: %d rows", n)
	}

	// a complete one-to-one mapping is accepted
	if rec := post(`{"a":"1","b":"2","c":"3"}`); rec.Code != http.StatusOK {
		t.Fatalf("valid one-to-one answer status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// TestAnswerOrderingFreeBetWager verifies ticket #311: an ordering question is
// a free bet — the player may wager any non-negative amount, including one the
// round's fixed wager list doesn't contain (a short round otherwise leaves
// only the default 1 to pick from). A negative wager is still rejected, and
// the fixed-wager pool check keeps applying to every other question type.
func TestAnswerOrderingFreeBetWager(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	qid := createOrderingQuestion(t, env, []models.QuestionOrderedItem{
		{Text: "First"}, {Text: "Second"}, {Text: "Third"},
	})
	session, p1, _ := newStructuredSession(t, env, qid)

	post := func(wager float64) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		body, err := json.Marshal(map[string]interface{}{
			"player_id": string(p1), "answer": `["First","Second","Third"]`, "wager": wager,
			"round_id": 0, "question_id": 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		setPlayer(c, p1)
		env.AnswerQuestion(c)
		return recorder
	}

	// a free bet the round's wager list (100) doesn't contain is accepted
	if rec := post(42); rec.Code != http.StatusOK {
		t.Fatalf("free-bet wager 42 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// zero is a legal free bet too
	if rec := post(0); rec.Code != http.StatusOK {
		t.Fatalf("free-bet wager 0 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// negative wagers are still rejected
	if rec := post(-5); rec.Code != http.StatusBadRequest {
		t.Fatalf("wager -5 status = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// the accepted answers carry the wagers they were posted with
	rows, err := env.Db.Query(`SELECT wager FROM answer
		WHERE session_id = ? AND player_id = ? ORDER BY rowid`, session.ID, string(p1))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var wagers []float64
	for rows.Next() {
		var w float64
		if err := rows.Scan(&w); err != nil {
			t.Fatal(err)
		}
		wagers = append(wagers, w)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(wagers) != 2 || wagers[0] != 42 || wagers[1] != 0 {
		t.Fatalf("stored wagers = %v, want [42 0]", wagers)
	}

	// every other question type still draws from the round's fixed wager list
	freeform := createQuestion(t, env, "f?", "a", "Cat F")
	ffSession, ffPlayer, _ := newStructuredSession(t, env, freeform)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: ffSession.ID}}
	body, err := json.Marshal(map[string]interface{}{
		"player_id": string(ffPlayer), "answer": "a", "wager": 42,
		"round_id": 0, "question_id": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+ffSession.ID+"/answer", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	setPlayer(c, ffPlayer)
	env.AnswerQuestion(c)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("freeform wager 42 status = %d, want 400: %s", recorder.Code, recorder.Body.String())
	}
}

// TestAnswerRiskyOrderingKeepsRiskyRules pins the branch order in
// AnswerQuestion: a risky-wager ORDERING question follows the risky rules
// (0..max_wager in 0.5 steps, ticket #295) rather than the #311 free bet — a
// legal half-step bet is accepted and a non-multiple like 0.3 is rejected even
// though the free bet would take it.
func TestAnswerRiskyOrderingKeepsRiskyRules(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	qid := createOrderingQuestion(t, env, []models.QuestionOrderedItem{
		{Text: "First"}, {Text: "Second"}, {Text: "Third"},
	})
	// mark the question risky (max wager 1) the way newRiskyFixture does,
	// keeping the ordering payload intact
	if err := common.Set((*common.Env)(env), common.QuestionTable, qid,
		&models.Question{
			Question: "O?", QuestionType: "ordering",
			Ordered:    []models.QuestionOrderedItem{{Text: "First"}, {Text: "Second"}, {Text: "Third"}},
			RiskyWager: true, MaxWager: 1,
		}); err != nil {
		t.Fatal(err)
	}
	session, p1, _ := newStructuredSession(t, env, qid)

	post := func(wager float64) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		body, err := json.Marshal(map[string]interface{}{
			"player_id": string(p1), "answer": `["First","Second","Third"]`, "wager": wager,
			"round_id": 0, "question_id": 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		setPlayer(c, p1)
		env.AnswerQuestion(c)
		return recorder
	}

	// a legal risky half-step bet is accepted (the free bet would accept it too)
	if rec := post(0.5); rec.Code != http.StatusOK {
		t.Fatalf("risky ordering wager 0.5 status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// 0.3 is not a 0.5 multiple — the risky rules reject it where the free
	// bet would have accepted it
	if rec := post(0.3); rec.Code != http.StatusBadRequest {
		t.Fatalf("risky ordering wager 0.3 status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// ---- question-type auto-scoring (ticket #99) ----

func createMCQuestion(t *testing.T, env *Env, choices []models.QuestionChoice) string {
	t.Helper()
	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "MC?", QuestionType: "multiple_choice", Choices: choices,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q.ID
}

func createMatchingQuestion(t *testing.T, env *Env, pairs []models.QuestionPair) string {
	t.Helper()
	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "M?", QuestionType: "matching", Pairs: pairs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q.ID
}

func createBucketingQuestion(t *testing.T, env *Env, buckets []models.QuestionBucket, items []models.QuestionBucketItem) string {
	t.Helper()
	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "B?", QuestionType: "bucketing", Buckets: buckets, Items: items,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q.ID
}

func createOrderingQuestion(t *testing.T, env *Env, ordered []models.QuestionOrderedItem) string {
	t.Helper()
	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "O?", QuestionType: "ordering", Ordered: ordered,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q.ID
}

func createNumericQuestion(t *testing.T, env *Env, answer string) string {
	t.Helper()
	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "N?", Answer: answer, QuestionType: "numeric",
	})
	if err != nil {
		t.Fatal(err)
	}
	return q.ID
}

// newStructuredSession builds a session around a single given question, two
// players, and the (0,0) snapshot set.
func newStructuredSession(t *testing.T, env *Env, questionId string) (session models.Session, p1 models.PlayerId, p2 models.PlayerId) {
	t.Helper()
	round := models.Round{Name: "R", Questions: []string{questionId}, Wagers: []int{100}}
	roundId, _, err := common.Create((*common.Env)(env), common.RoundTable, &round)
	if err != nil {
		t.Fatal(err)
	}
	game := models.Game{Name: "G", Rounds: []string{roundId}, RoundNames: map[string]string{roundId: "R"}}
	gameId, _, err := common.Create((*common.Env)(env), common.GameTable, &game)
	if err != nil {
		t.Fatal(err)
	}

	mod := createPlayer(t, env, "mod")
	p1 = createPlayer(t, env, "team-1")
	p2 = createPlayer(t, env, "team-2")

	sessionId, _, err := common.Create((*common.Env)(env), common.SessionTable,
		&models.Session{Name: "S", GameId: gameId, Moderator: mod})
	if err != nil {
		t.Fatal(err)
	}
	if err := common.IncrementState((*common.Env)(env), sessionId); err != nil {
		t.Fatal(err)
	}
	for _, p := range []models.PlayerId{p1, p2} {
		if err := common.Push((*common.Env)(env), common.SessionTable, sessionId, models.Players, p); err != nil {
			t.Fatal(err)
		}
	}

	if err := common.GetOne((*common.Env)(env), common.SessionTable, sessionId, &session); err != nil {
		t.Fatal(err)
	}
	if err := _setCurrentRound(env, &session, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := common.GetOne((*common.Env)(env), common.SessionTable, sessionId, &session); err != nil {
		t.Fatal(err)
	}
	return session, p1, p2
}

func addPlayerToSession(t *testing.T, env *Env, sessionId, teamName string) models.PlayerId {
	t.Helper()
	p := createPlayer(t, env, teamName)
	if err := common.Push((*common.Env)(env), common.SessionTable, sessionId, models.Players, p); err != nil {
		t.Fatal(err)
	}
	return p
}

// addAnswer records one answer for the (0,0) question.
func addAnswer(t *testing.T, env *Env, sessionId string, player models.PlayerId, answer string, wager int) {
	t.Helper()
	r := 0
	q := 0
	if _, _, err := common.Create((*common.Env)(env), common.AnswerTable, &models.Answer{
		SessionId: sessionId, RoundIndex: &r, QuestionIndex: &q, PlayerId: player,
		Answer: answer, Wager: float64(wager),
	}); err != nil {
		t.Fatal(err)
	}
}

// TestSetCurrentQuestionSnapshotsStructuredType verifies that setting the
// current question writes the question_type to session_question and copies the
// canonical choice/match rows into the snapshot child tables.
func TestSetCurrentQuestionSnapshotsStructuredType(t *testing.T) {
	env := openSessionTestDB(t)

	// multiple_choice snapshot
	mcID := createMCQuestion(t, env, []models.QuestionChoice{{Text: "A", IsCorrect: true}, {Text: "B"}})
	session, _, _ := newStructuredSession(t, env, mcID)
	var typ string
	if err := env.Db.QueryRow(
		`SELECT question_type FROM session_question WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session.ID).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != "multiple_choice" {
		t.Errorf("session_question question_type = %q, want multiple_choice", typ)
	}
	var n int
	if err := env.Db.QueryRow(
		`SELECT count(*) FROM session_question_choice WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("snapshot choices = %d, want 2", n)
	}

	// matching snapshot
	mtID := createMatchingQuestion(t, env, []models.QuestionPair{{Left: "1", Right: "A"}, {Left: "2", Right: "B"}})
	session2, _, _ := newStructuredSession(t, env, mtID)
	if err := env.Db.QueryRow(
		`SELECT question_type FROM session_question WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session2.ID).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != "matching" {
		t.Errorf("session_question question_type = %q, want matching", typ)
	}
	if err := env.Db.QueryRow(
		`SELECT count(*) FROM session_question_match WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session2.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("snapshot matches = %d, want 2", n)
	}

	// bucketing snapshot
	bkID := createBucketingQuestion(t, env,
		[]models.QuestionBucket{{Text: "B1"}, {Text: "B2"}},
		[]models.QuestionBucketItem{{Text: "I1", Bucket: "B1"}, {Text: "I2", Bucket: "B2"}})
	session3, _, _ := newStructuredSession(t, env, bkID)
	if err := env.Db.QueryRow(
		`SELECT question_type FROM session_question WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session3.ID).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != "bucketing" {
		t.Errorf("session_question question_type = %q, want bucketing", typ)
	}
	if err := env.Db.QueryRow(
		`SELECT count(*) FROM session_question_bucket WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session3.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("snapshot buckets = %d, want 2", n)
	}
	if err := env.Db.QueryRow(
		`SELECT count(*) FROM session_question_bucket_item WHERE session_id = ? AND round_index = 0 AND question_index = 0`,
		session3.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("snapshot bucket items = %d, want 2", n)
	}
}

// TestAutoScoreMultipleChoice verifies MC auto-scoring: the answer equals the
// snapshot's correct option text ⇒ correct, anything else ⇒ incorrect, and the
// mod's correct flags are ignored (ScoreOverride is still honored).
func TestAutoScoreMultipleChoice(t *testing.T) {
	env := openSessionTestDB(t)
	qid := createMCQuestion(t, env, []models.QuestionChoice{{Text: "Rome"}, {Text: "Paris", IsCorrect: true}, {Text: "Tokyo"}})
	session, p1, p2 := newStructuredSession(t, env, qid)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")

	// p1 correct option, p2 wrong option, p3 unknown text
	addAnswer(t, env, session.ID, p1, "Paris", 100)
	addAnswer(t, env, session.ID, p2, "Rome", 200)
	addAnswer(t, env, session.ID, p3, "Atlantis", 300)

	// mod's flags are deliberately wrong: they must be IGNORED for structured types
	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: false},
		p2: {Correct: true},
		p3: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 100 {
		t.Errorf("p1 = correct:%v points:%v, want correct with 100 (flag was ignored)", got[p1].Correct, got[p1].PointsAwarded)
	}
	if got[p2].Correct || got[p2].PointsAwarded != 0 {
		t.Errorf("p2 = correct:%v points:%v, want incorrect with 0", got[p2].Correct, got[p2].PointsAwarded)
	}
	if got[p3].Correct || got[p3].PointsAwarded != 0 {
		t.Errorf("p3 = correct:%v points:%v, want incorrect with 0 (unknown text)", got[p3].Correct, got[p3].PointsAwarded)
	}

	// ScoreOverride is still honored for a correct structured answer
	override := 50.0
	if err := scoreQuestionTx(env, session, models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: false, ScoreOverride: &override},
			p2: {Correct: false},
			p3: {Correct: false},
		},
	}, 0, 0); err != nil {
		t.Fatal(err)
	}
	answers, err = latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got = map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 50 {
		t.Errorf("p1 override = correct:%v points:%v, want correct with 50", got[p1].Correct, got[p1].PointsAwarded)
	}
}

// TestAutoScoreMultipleChoiceOverrideWins verifies ticket #294: on an
// auto-scored question an explicit moderator override wins over the
// auto-scored result — including for a player the auto-scorer judged wrong
// (awarded the override and marked correct). An override of 0 marks the
// answer incorrect, and a player with no override stays auto-scored (the
// mod's correct flag is ignored).
func TestAutoScoreMultipleChoiceOverrideWins(t *testing.T) {
	env := openSessionTestDB(t)
	qid := createMCQuestion(t, env, []models.QuestionChoice{{Text: "Rome"}, {Text: "Paris", IsCorrect: true}, {Text: "Tokyo"}})
	session, p1, p2 := newStructuredSession(t, env, qid)

	addAnswer(t, env, session.ID, p1, "Paris", 100) // auto-correct
	addAnswer(t, env, session.ID, p2, "Rome", 200)  // auto-wrong

	// p1: override nonzero on an auto-correct answer; p2: override nonzero on
	// an auto-wrong answer — the override wins for both.
	fifty := 50.0
	seventyfive := 75.0
	if err := scoreQuestionTx(env, session, models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: false, ScoreOverride: &fifty},
			p2: {Correct: false, ScoreOverride: &seventyfive},
		},
	}, 0, 0); err != nil {
		t.Fatal(err)
	}
	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 50 {
		t.Errorf("p1 = correct:%v points:%v, want correct with 50 (override on auto-correct)", got[p1].Correct, got[p1].PointsAwarded)
	}
	if !got[p2].Correct || got[p2].PointsAwarded != 75 {
		t.Errorf("p2 = correct:%v points:%v, want correct with 75 (override wins over auto-wrong)", got[p2].Correct, got[p2].PointsAwarded)
	}

	// rescore: override 0 on an auto-correct answer -> incorrect with 0; no
	// override on an auto-wrong answer -> stays auto-scored (incorrect, 0),
	// the mod's correct flag is ignored.
	zero := 0.0
	if err := scoreQuestionTx(env, session, models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true, ScoreOverride: &zero},
			p2: {Correct: true},
		},
	}, 0, 0); err != nil {
		t.Fatal(err)
	}
	answers, err = latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got = map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if got[p1].Correct || got[p1].PointsAwarded != 0 {
		t.Errorf("p1 = correct:%v points:%v, want incorrect with 0 (override 0)", got[p1].Correct, got[p1].PointsAwarded)
	}
	if got[p2].Correct || got[p2].PointsAwarded != 0 {
		t.Errorf("p2 = correct:%v points:%v, want incorrect with 0 (no override, auto-wrong)", got[p2].Correct, got[p2].PointsAwarded)
	}
}

// TestAutoScoreMatching verifies matching auto-scoring: only a complete and
// correct left->right mapping scores; partial, wrong, or malformed-JSON answers
// are incorrect (not an error).
func TestAutoScoreMatching(t *testing.T) {
	env := openSessionTestDB(t)
	qid := createMatchingQuestion(t, env, []models.QuestionPair{{Left: "1", Right: "A"}, {Left: "2", Right: "B"}})
	session, p1, p2 := newStructuredSession(t, env, qid)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")
	p4 := addPlayerToSession(t, env, session.ID, "team-4")

	addAnswer(t, env, session.ID, p1, `{"1":"A","2":"B"}`, 100) // complete + correct
	addAnswer(t, env, session.ID, p2, `{"1":"A"}`, 200)         // partial
	addAnswer(t, env, session.ID, p3, `{"1":"B","2":"A"}`, 300) // wrong mapping
	addAnswer(t, env, session.ID, p4, "not-json", 400)          // malformed JSON

	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: false},
		p2: {Correct: true},
		p3: {Correct: true},
		p4: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 100 {
		t.Errorf("p1 = correct:%v points:%v, want correct with 100", got[p1].Correct, got[p1].PointsAwarded)
	}
	if got[p2].Correct || got[p2].PointsAwarded != 0 {
		t.Errorf("p2 = correct:%v points:%v, want incorrect (partial mapping)", got[p2].Correct, got[p2].PointsAwarded)
	}
	if got[p3].Correct || got[p3].PointsAwarded != 0 {
		t.Errorf("p3 = correct:%v points:%v, want incorrect (wrong mapping)", got[p3].Correct, got[p3].PointsAwarded)
	}
	if got[p4].Correct || got[p4].PointsAwarded != 0 {
		t.Errorf("p4 = correct:%v points:%v, want incorrect (malformed JSON)", got[p4].Correct, got[p4].PointsAwarded)
	}
}

// TestScoreQuestionBucketingPartialCredit verifies that a bucketing question
// with a points-per-correct-answer value awards partial credit (ticket #292):
// each correctly bucketed item earns PointsPerCorrect points, the round wager
// is ignored, and only a fully-correct answer is marked correct.
func TestScoreQuestionBucketingPartialCredit(t *testing.T) {
	env := openSessionTestDB(t)

	// 4 items, 2 buckets, 2 points per correct item (max 8).
	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "Capital?", QuestionType: "bucketing",
		Buckets: []models.QuestionBucket{{Text: "yes"}, {Text: "no"}},
		Items: []models.QuestionBucketItem{
			{Text: "Atlanta", Bucket: "yes"},
			{Text: "Orlando", Bucket: "no"},
			{Text: "Dallas", Bucket: "no"},
			{Text: "Charleston", Bucket: "yes"},
		},
		PointsPerCorrect: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	session, p1, p2 := newStructuredSession(t, env, q.ID)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")
	p4 := addPlayerToSession(t, env, session.ID, "team-4")

	// p1: 3 of 4 correct (Charleston wrong) -> 6 points.
	addAnswer(t, env, session.ID, p1, `{"Atlanta":"yes","Orlando":"no","Dallas":"no","Charleston":"no"}`, 100)
	// p2: all 4 correct -> 8 points.
	addAnswer(t, env, session.ID, p2, `{"Atlanta":"yes","Orlando":"no","Dallas":"no","Charleston":"yes"}`, 200)
	// p3: all wrong -> 0 points.
	addAnswer(t, env, session.ID, p3, `{"Atlanta":"no","Orlando":"yes","Dallas":"yes","Charleston":"no"}`, 300)
	// p4: 1 of 4 correct -> 2 points.
	addAnswer(t, env, session.ID, p4, `{"Atlanta":"yes","Orlando":"yes","Dallas":"yes","Charleston":"no"}`, 400)

	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: false},
		p2: {Correct: false},
		p3: {Correct: false},
		p4: {Correct: false},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if got[p1].PointsAwarded != 6 || got[p1].Correct {
		t.Errorf("p1 points=%v correct=%v, want 6 (3 correct * 2) and not fully correct", got[p1].PointsAwarded, got[p1].Correct)
	}
	if got[p2].PointsAwarded != 8 || !got[p2].Correct {
		t.Errorf("p2 points=%v correct=%v, want 8 (all 4) and correct", got[p2].PointsAwarded, got[p2].Correct)
	}
	if got[p3].PointsAwarded != 0 || got[p3].Correct {
		t.Errorf("p3 points=%v correct=%v, want 0", got[p3].PointsAwarded, got[p3].Correct)
	}
	if got[p4].PointsAwarded != 2 || got[p4].Correct {
		t.Errorf("p4 points=%v correct=%v, want 2 (1 correct * 2)", got[p4].PointsAwarded, got[p4].Correct)
	}
}

// TestScoreQuestionBucketingPartialCreditOverrideWins verifies ticket #294 on a
// points-per-correct question: an explicit override wins over the per-item
// partial credit (and over an auto-wrong answer), while a player with no
// override keeps the partial-credit award.
func TestScoreQuestionBucketingPartialCreditOverrideWins(t *testing.T) {
	env := openSessionTestDB(t)

	q, err := questions.CreateOneQuestion((*questions.Env)(env), "user-1", models.Question{
		Question: "Capital?", QuestionType: "bucketing",
		Buckets: []models.QuestionBucket{{Text: "yes"}, {Text: "no"}},
		Items: []models.QuestionBucketItem{
			{Text: "Atlanta", Bucket: "yes"},
			{Text: "Orlando", Bucket: "no"},
			{Text: "Dallas", Bucket: "no"},
			{Text: "Charleston", Bucket: "yes"},
		},
		PointsPerCorrect: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	session, p1, p2 := newStructuredSession(t, env, q.ID)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")

	// p1: partial (3 of 4 correct -> 6); p2: all correct (8); p3: all wrong (0).
	addAnswer(t, env, session.ID, p1, `{"Atlanta":"yes","Orlando":"no","Dallas":"no","Charleston":"no"}`, 100)
	addAnswer(t, env, session.ID, p2, `{"Atlanta":"yes","Orlando":"no","Dallas":"no","Charleston":"yes"}`, 200)
	addAnswer(t, env, session.ID, p3, `{"Atlanta":"no","Orlando":"yes","Dallas":"yes","Charleston":"no"}`, 300)

	// override 50 on the partial player (would be 6) and 25 on the auto-wrong
	// player (would be 0) — the override wins for both; p2 has no override so
	// keeps the partial-credit 8.
	fifty := 50.0
	twentyfive := 25.0
	if err := scoreQuestionTx(env, session, models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: false, ScoreOverride: &fifty},
			p2: {Correct: false},
			p3: {Correct: false, ScoreOverride: &twentyfive},
		},
	}, 0, 0); err != nil {
		t.Fatal(err)
	}
	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if got[p1].PointsAwarded != 50 || !got[p1].Correct {
		t.Errorf("p1 points=%v correct=%v, want 50 and correct (override wins over partial 6)", got[p1].PointsAwarded, got[p1].Correct)
	}
	if got[p3].PointsAwarded != 25 || !got[p3].Correct {
		t.Errorf("p3 points=%v correct=%v, want 25 and correct (override wins over auto-wrong 0)", got[p3].PointsAwarded, got[p3].Correct)
	}
	if got[p2].PointsAwarded != 8 || !got[p2].Correct {
		t.Errorf("p2 points=%v correct=%v, want 8 and correct (no override, partial credit)", got[p2].PointsAwarded, got[p2].Correct)
	}
}

// TestStructuredPlayerView verifies the player-facing current-question view
// exposes the structured payload (choices / lefts / rights) but blanks the
// answer key pre-score — nothing reveals the correct option or pairing.
func TestStructuredPlayerView(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	// multiple_choice: choices present, answer blanked pre-score
	mcID := createMCQuestion(t, env, []models.QuestionChoice{{Text: "A", IsCorrect: true}, {Text: "B"}})
	session, _, p1 := newStructuredSession(t, env, mcID)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: session.ID}}
	c.Request = httptest.NewRequest(http.MethodGet,
		"/gameplay/session/"+session.ID+"/current-question", nil)
	setPlayer(c, p1)
	env.GetCurrentQuestion(c)
	var q models.QuestionInRound
	if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
		t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
	}
	if len(q.Choices) != 2 {
		t.Errorf("player choices = %+v, want 2 options", q.Choices)
	}
	if q.Answer != "" {
		t.Errorf("player saw the MC answer key pre-score: %q", q.Answer)
	}

	// matching: lefts/rights present, no pairing revealed pre-score
	mtID := createMatchingQuestion(t, env, []models.QuestionPair{{Left: "1", Right: "A"}, {Left: "2", Right: "B"}})
	session2, _, p2 := newStructuredSession(t, env, mtID)
	recorder = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: session2.ID}}
	c.Request = httptest.NewRequest(http.MethodGet,
		"/gameplay/session/"+session2.ID+"/current-question", nil)
	setPlayer(c, p2)
	env.GetCurrentQuestion(c)
	if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
		t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
	}
	if len(q.Lefts) != 2 || len(q.Rights) != 2 {
		t.Errorf("player lefts/rights = %+v / %+v, want 2 each", q.Lefts, q.Rights)
	}
	if q.Answer != "" {
		t.Errorf("player saw the matching answer key pre-score: %q", q.Answer)
	}

	// bucketing: items/buckets present, no mapping revealed pre-score
	bkID := createBucketingQuestion(t, env,
		[]models.QuestionBucket{{Text: "Amphibian"}, {Text: "Mammal"}},
		[]models.QuestionBucketItem{
			{Text: "frog", Bucket: "Amphibian"},
			{Text: "lion", Bucket: "Mammal"},
			{Text: "human", Bucket: "Mammal"},
		})
	session3, _, p3 := newStructuredSession(t, env, bkID)
	recorder = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: session3.ID}}
	c.Request = httptest.NewRequest(http.MethodGet,
		"/gameplay/session/"+session3.ID+"/current-question", nil)
	setPlayer(c, p3)
	env.GetCurrentQuestion(c)
	if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
		t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
	}
	if len(q.Items) != 3 || len(q.Buckets) != 2 {
		t.Errorf("player items/buckets = %+v / %+v, want 3 items and 2 buckets", q.Items, q.Buckets)
	}
	if q.Answer != "" {
		t.Errorf("player saw the bucketing answer key pre-score: %q", q.Answer)
	}
	if len(q.ItemBuckets) != 0 {
		t.Errorf("player saw the bucketing item->bucket mapping pre-score: %v", q.ItemBuckets)
	}

	// The mod's view carries the canonical item -> bucket mapping — it is the
	// answer key, so it is served pre-score (like Answer) for the mod only.
	recorder = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: session3.ID}}
	c.Request = httptest.NewRequest(http.MethodGet,
		"/gameplay/session/"+session3.ID+"/current-question", nil)
	setPlayer(c, session3.Moderator)
	env.GetCurrentQuestion(c)
	if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
		t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
	}
	wantItemBuckets := []string{"Amphibian", "Mammal", "Mammal"}
	if len(q.ItemBuckets) != 3 || !sameOrder(q.ItemBuckets, wantItemBuckets) {
		t.Errorf("mod item->bucket mapping = %v, want %v", q.ItemBuckets, wantItemBuckets)
	}
	if !sameOrder(q.Items, []string{"frog", "lion", "human"}) {
		t.Errorf("mod items = %v, want canonical order", q.Items)
	}
}

// TestMatchingRightsShuffledForPlayers verifies ticket #161: pre-score, the
// player-facing rights column of a matching question is a deterministic
// permutation of the canonical pairs — the same order for every player and
// every refetch — while the mod's view stays canonical (it is the answer
// key). Once scored, the player's view returns to canonical order, revealing
// the correct pairing the way multiple-choice reveals its answer.
func TestMatchingRightsShuffledForPlayers(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	pairs := []models.QuestionPair{
		{Left: "1", Right: "A"},
		{Left: "2", Right: "B"},
		{Left: "3", Right: "C"},
	}
	mtID := createMatchingQuestion(t, env, pairs)
	session, p1, p2 := newStructuredSession(t, env, mtID)

	fetch := func(player models.PlayerId) models.QuestionInRound {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		c.Request = httptest.NewRequest(http.MethodGet,
			"/gameplay/session/"+session.ID+"/current-question", nil)
		setPlayer(c, player)
		env.GetCurrentQuestion(c)
		var q models.QuestionInRound
		if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
			t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
		}
		return q
	}

	canonical := make([]string, 0, len(pairs))
	for _, p := range pairs {
		canonical = append(canonical, p.Right)
	}

	// pre-score: players see a permutation of the canonical rights, identical
	// across players and across refetches
	q1 := fetch(p1)
	q1again := fetch(p1)
	q2 := fetch(p2)
	if len(q1.Rights) != len(pairs) {
		t.Fatalf("player rights = %v, want %d entries", q1.Rights, len(pairs))
	}
	if !sameStrings(q1.Rights, canonical) {
		t.Errorf("player rights %v are not a permutation of canonical %v", q1.Rights, canonical)
	}
	if !sameOrder(q1.Rights, q1again.Rights) {
		t.Errorf("refetch changed the player's rights order: %v vs %v", q1.Rights, q1again.Rights)
	}
	if !sameOrder(q1.Rights, q2.Rights) {
		t.Errorf("players saw different rights orders: %v vs %v", q1.Rights, q2.Rights)
	}

	// the mod's view stays canonical — it is the answer key
	qMod := fetch(session.Moderator)
	if !sameOrder(qMod.Rights, canonical) {
		t.Errorf("mod rights %v, want canonical %v", qMod.Rights, canonical)
	}

	// once scored, the player's view returns to canonical (answer reveal)
	addAnswer(t, env, session.ID, p1, `{"1":"A","2":"B","3":"C"}`, 100)
	addAnswer(t, env, session.ID, p2, `{"1":"A","2":"B","3":"C"}`, 100)
	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: true},
		p2: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}
	qScored := fetch(p1)
	if !sameOrder(qScored.Rights, canonical) {
		t.Errorf("post-score player rights %v, want canonical %v", qScored.Rights, canonical)
	}
}

// TestAnswerRejectsInvalidBucketing verifies ticket #164: the API rejects a
// bucketing answer that isn't a complete item->bucket mapping — unknown item,
// unknown bucket, missing item, malformed JSON — with a 400 and stores
// nothing, while a valid many-to-one answer (several items in one bucket) is
// accepted.
func TestAnswerRejectsInvalidBucketing(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	qid := createBucketingQuestion(t, env,
		[]models.QuestionBucket{{Text: "Amphibian"}, {Text: "Reptile"}, {Text: "Mammal"}},
		[]models.QuestionBucketItem{
			{Text: "frog", Bucket: "Amphibian"},
			{Text: "lion", Bucket: "Mammal"},
			{Text: "human", Bucket: "Mammal"},
		})
	session, p1, _ := newStructuredSession(t, env, qid)

	post := func(answer string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		body, err := json.Marshal(map[string]interface{}{
			"player_id": string(p1), "answer": answer, "wager": 100,
			"round_id": 0, "question_id": 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		setPlayer(c, p1)
		env.AnswerQuestion(c)
		return recorder
	}

	invalid := map[string]string{
		"unknown item":   `{"frog":"Amphibian","lion":"Mammal","dog":"Mammal"}`,
		"unknown bucket": `{"frog":"Amphibian","lion":"Mammal","human":"Fish"}`,
		"missing item":   `{"frog":"Amphibian","lion":"Mammal"}`,
		"malformed JSON": "frog->Amphibian",
	}
	for name, answer := range invalid {
		rec := post(answer)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Errors string `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: bad error response %q: %v", name, rec.Body.String(), err)
		}
		if resp.Errors == "" {
			t.Errorf("%s: expected an error, got %s", name, rec.Body.String())
		}
	}

	// none of the rejected answers were stored
	var n int
	if err := env.Db.QueryRow(`SELECT count(*) FROM answer
		WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rejected bucketing answers were stored: %d rows", n)
	}

	// a valid many-to-one mapping (two items share a bucket) is accepted
	if rec := post(`{"frog":"Amphibian","lion":"Mammal","human":"Mammal"}`); rec.Code != http.StatusOK {
		t.Fatalf("valid many-to-one answer status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// TestAnswerRejectsInvalidOrdering verifies ticket #212: the API rejects an
// ordering answer that isn't a permutation of the question's Ordered items —
// unknown item, duplicate, missing item, malformed JSON — with a 400 and
// stores nothing, while any valid permutation (including a non-canonical one)
// is accepted.
func TestAnswerRejectsInvalidOrdering(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	qid := createOrderingQuestion(t, env, []models.QuestionOrderedItem{
		{Text: "Wyoming"},
		{Text: "Georgia"},
		{Text: "Texas"},
		{Text: "California"},
	})
	session, p1, _ := newStructuredSession(t, env, qid)

	post := func(answer string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		body, err := json.Marshal(map[string]interface{}{
			"player_id": string(p1), "answer": answer, "wager": 100,
			"round_id": 0, "question_id": 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		setPlayer(c, p1)
		env.AnswerQuestion(c)
		return recorder
	}

	invalid := map[string]string{
		"unknown item":   `["Wyoming","Georgia","Texas","Florida"]`,
		"duplicate item": `["Wyoming","Wyoming","Texas","California"]`,
		"missing item":   `["Wyoming","Georgia","Texas"]`,
		"malformed JSON": "Wyoming->Georgia",
	}
	for name, answer := range invalid {
		rec := post(answer)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Errors string `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: bad error response %q: %v", name, rec.Body.String(), err)
		}
		if resp.Errors == "" {
			t.Errorf("%s: expected an error, got %s", name, rec.Body.String())
		}
	}

	// none of the rejected answers were stored
	var n int
	if err := env.Db.QueryRow(`SELECT count(*) FROM answer
		WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rejected ordering answers were stored: %d rows", n)
	}

	// any valid permutation — here one that is neither canonical nor reversed —
	// is accepted (correctness is decided at score time, ticket #212)
	if rec := post(`["Georgia","Wyoming","California","Texas"]`); rec.Code != http.StatusOK {
		t.Fatalf("valid permutation answer status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// TestAutoScoreBucketing verifies bucketing auto-scoring: only a complete and
// correct item->bucket mapping scores; partial, wrong, or malformed-JSON
// answers are incorrect (not an error). Many items may share a bucket.
func TestAutoScoreBucketing(t *testing.T) {
	env := openSessionTestDB(t)
	qid := createBucketingQuestion(t, env,
		[]models.QuestionBucket{{Text: "Amphibian"}, {Text: "Mammal"}},
		[]models.QuestionBucketItem{
			{Text: "frog", Bucket: "Amphibian"},
			{Text: "lion", Bucket: "Mammal"},
			{Text: "human", Bucket: "Mammal"},
		})
	session, p1, p2 := newStructuredSession(t, env, qid)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")
	p4 := addPlayerToSession(t, env, session.ID, "team-4")

	addAnswer(t, env, session.ID, p1, `{"frog":"Amphibian","lion":"Mammal","human":"Mammal"}`, 100)    // complete + correct
	addAnswer(t, env, session.ID, p2, `{"frog":"Amphibian","lion":"Mammal"}`, 200)                     // partial
	addAnswer(t, env, session.ID, p3, `{"frog":"Mammal","lion":"Amphibian","human":"Amphibian"}`, 300) // wrong mapping
	addAnswer(t, env, session.ID, p4, "not-json", 400)                                                 // malformed JSON

	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: false},
		p2: {Correct: true},
		p3: {Correct: true},
		p4: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 100 {
		t.Errorf("p1 = correct:%v points:%v, want correct with 100", got[p1].Correct, got[p1].PointsAwarded)
	}
	if got[p2].Correct || got[p2].PointsAwarded != 0 {
		t.Errorf("p2 = correct:%v points:%v, want incorrect (partial mapping)", got[p2].Correct, got[p2].PointsAwarded)
	}
	if got[p3].Correct || got[p3].PointsAwarded != 0 {
		t.Errorf("p3 = correct:%v points:%v, want incorrect (wrong mapping)", got[p3].Correct, got[p3].PointsAwarded)
	}
	if got[p4].Correct || got[p4].PointsAwarded != 0 {
		t.Errorf("p4 = correct:%v points:%v, want incorrect (malformed JSON)", got[p4].Correct, got[p4].PointsAwarded)
	}
}

// TestAutoScoreOrdering verifies ticket #212: ordering auto-scoring is
// all-or-nothing — the canonical order scores, the reversed order also scores
// (players commonly trip over ascending/descending but still reach the
// "correct" answer, per #207), and any other permutation, a partial answer, or
// malformed JSON is incorrect. The mod's correct flags are ignored.
func TestAutoScoreOrdering(t *testing.T) {
	env := openSessionTestDB(t)
	qid := createOrderingQuestion(t, env, []models.QuestionOrderedItem{
		{Text: "Alabama"},
		{Text: "Alaska"},
		{Text: "Arizona"},
		{Text: "California"},
	})
	session, p1, p2 := newStructuredSession(t, env, qid)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")
	p4 := addPlayerToSession(t, env, session.ID, "team-4")
	p5 := addPlayerToSession(t, env, session.ID, "team-5")

	addAnswer(t, env, session.ID, p1, `["Alabama","Alaska","Arizona","California"]`, 100) // canonical order
	addAnswer(t, env, session.ID, p2, `["California","Arizona","Alaska","Alabama"]`, 200) // reversed order
	addAnswer(t, env, session.ID, p3, `["Alaska","Alabama","California","Arizona"]`, 300) // wrong order
	addAnswer(t, env, session.ID, p4, `["Alabama","Alaska","Arizona"]`, 400)              // partial
	addAnswer(t, env, session.ID, p5, "not-json", 500)                                    // malformed JSON

	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: false},
		p2: {Correct: false},
		p3: {Correct: true},
		p4: {Correct: true},
		p5: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if !got[p1].Correct || got[p1].PointsAwarded != 100 {
		t.Errorf("p1 = correct:%v points:%v, want correct with 100 (canonical order)", got[p1].Correct, got[p1].PointsAwarded)
	}
	if !got[p2].Correct || got[p2].PointsAwarded != 200 {
		t.Errorf("p2 = correct:%v points:%v, want correct with 200 (reversed order)", got[p2].Correct, got[p2].PointsAwarded)
	}
	if got[p3].Correct || got[p3].PointsAwarded != 0 {
		t.Errorf("p3 = correct:%v points:%v, want incorrect (wrong order)", got[p3].Correct, got[p3].PointsAwarded)
	}
	if got[p4].Correct || got[p4].PointsAwarded != 0 {
		t.Errorf("p4 = correct:%v points:%v, want incorrect (partial)", got[p4].Correct, got[p4].PointsAwarded)
	}
	if got[p5].Correct || got[p5].PointsAwarded != 0 {
		t.Errorf("p5 = correct:%v points:%v, want incorrect (malformed JSON)", got[p5].Correct, got[p5].PointsAwarded)
	}
}

// TestAnswerRejectsInvalidNumeric verifies ticket #285: a numeric question
// only accepts a numeric answer; empty and non-numeric answers are rejected
// with 400 and not stored, while a valid number (decimal or negative) is
// accepted.
func TestAnswerRejectsInvalidNumeric(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	qid := createNumericQuestion(t, env, "12.5")
	session, p1, _ := newStructuredSession(t, env, qid)

	post := func(answer string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		body, err := json.Marshal(map[string]interface{}{
			"player_id": string(p1), "answer": answer, "wager": 100,
			"round_id": 0, "question_id": 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		c.Request = httptest.NewRequest(http.MethodPost, "/gameplay/session/"+session.ID+"/answer", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		setPlayer(c, p1)
		env.AnswerQuestion(c)
		return recorder
	}

	invalid := map[string]string{
		"letters": "twelve",
		"mixed":   "12abc",
		"symbols": "$12",
	}
	for name, answer := range invalid {
		rec := post(answer)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Errors string `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: bad error response %q: %v", name, rec.Body.String(), err)
		}
		if resp.Errors == "" {
			t.Errorf("%s: expected an error, got %s", name, rec.Body.String())
		}
	}

	// none of the rejected answers were stored
	var n int
	if err := env.Db.QueryRow(`SELECT count(*) FROM answer
		WHERE session_id = ? AND player_id = ?`, session.ID, string(p1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rejected numeric answers were stored: %d rows", n)
	}

	// a valid decimal answer is accepted
	if rec := post("12.5"); rec.Code != http.StatusOK {
		t.Fatalf("valid numeric answer status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// a negative answer is accepted
	if rec := post("-3"); rec.Code != http.StatusOK {
		t.Fatalf("negative numeric answer status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// TestScoreQuestionNumericManual verifies ticket #285: a numeric question is
// scored manually by the mod (like freeform), NOT auto-scored. The mod's
// correct flags are honored — a player marked correct gets the wager even if
// their number is off, and a player marked incorrect gets 0 even if their
// number is exact. The off-by amount is only a display aid for the mod.
func TestScoreQuestionNumericManual(t *testing.T) {
	env := openSessionTestDB(t)
	qid := createNumericQuestion(t, env, "100")
	session, p1, p2 := newStructuredSession(t, env, qid)
	p3 := addPlayerToSession(t, env, session.ID, "team-3")

	addAnswer(t, env, session.ID, p1, "100", 100) // exact, but the mod marks it incorrect
	addAnswer(t, env, session.ID, p2, "101", 200) // off-by-1, the mod marks it correct
	addAnswer(t, env, session.ID, p3, "500", 300) // far off, the mod marks it correct

	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: false},
		p2: {Correct: true},
		p3: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	answers, err := latestAnswersForQuestion(env, session.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[models.PlayerId]models.Answer{}
	for _, a := range answers {
		got[a.PlayerId] = a
	}
	if got[p1].Correct || got[p1].PointsAwarded != 0 {
		t.Errorf("p1 = correct:%v points:%v, want incorrect with 0 (mod marked off)", got[p1].Correct, got[p1].PointsAwarded)
	}
	if !got[p2].Correct || got[p2].PointsAwarded != 200 {
		t.Errorf("p2 = correct:%v points:%v, want correct with 200 (mod marked correct)", got[p2].Correct, got[p2].PointsAwarded)
	}
	if !got[p3].Correct || got[p3].PointsAwarded != 300 {
		t.Errorf("p3 = correct:%v points:%v, want correct with 300 (mod marked correct)", got[p3].Correct, got[p3].PointsAwarded)
	}
}

// TestBucketsShuffledForPlayers verifies ticket #164: pre-score, the
// player-facing bucket list of a bucketing question is a deterministic
// permutation of the canonical buckets — the same order for every player and
// every refetch — while the mod's view stays canonical (it is the answer
// key). Once scored, the player's view returns to canonical order, revealing
// the answer the way matching does.
func TestBucketsShuffledForPlayers(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	buckets := []models.QuestionBucket{{Text: "Amphibian"}, {Text: "Reptile"}, {Text: "Mammal"}}
	qid := createBucketingQuestion(t, env, buckets,
		[]models.QuestionBucketItem{
			{Text: "frog", Bucket: "Amphibian"},
			{Text: "snake", Bucket: "Reptile"},
			{Text: "lion", Bucket: "Mammal"},
		})
	session, p1, p2 := newStructuredSession(t, env, qid)

	fetch := func(player models.PlayerId) models.QuestionInRound {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		c.Request = httptest.NewRequest(http.MethodGet,
			"/gameplay/session/"+session.ID+"/current-question", nil)
		setPlayer(c, player)
		env.GetCurrentQuestion(c)
		var q models.QuestionInRound
		if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
			t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
		}
		return q
	}

	canonical := make([]string, 0, len(buckets))
	for _, b := range buckets {
		canonical = append(canonical, b.Text)
	}

	// pre-score: players see a permutation of the canonical buckets, identical
	// across players and across refetches; the items stay canonical
	q1 := fetch(p1)
	q1again := fetch(p1)
	q2 := fetch(p2)
	if len(q1.Buckets) != len(buckets) {
		t.Fatalf("player buckets = %v, want %d entries", q1.Buckets, len(buckets))
	}
	if !sameStrings(q1.Buckets, canonical) {
		t.Errorf("player buckets %v are not a permutation of canonical %v", q1.Buckets, canonical)
	}
	if !sameOrder(q1.Buckets, q1again.Buckets) {
		t.Errorf("refetch changed the player's bucket order: %v vs %v", q1.Buckets, q1again.Buckets)
	}
	if !sameOrder(q1.Buckets, q2.Buckets) {
		t.Errorf("players saw different bucket orders: %v vs %v", q1.Buckets, q2.Buckets)
	}
	if !sameOrder(q1.Items, []string{"frog", "snake", "lion"}) {
		t.Errorf("player items %v, want canonical item order", q1.Items)
	}

	// the mod's view stays canonical — it is the answer key
	qMod := fetch(session.Moderator)
	if !sameOrder(qMod.Buckets, canonical) {
		t.Errorf("mod buckets %v, want canonical %v", qMod.Buckets, canonical)
	}

	// once scored, the player's view returns to canonical (answer reveal)
	addAnswer(t, env, session.ID, p1, `{"frog":"Amphibian","snake":"Reptile","lion":"Mammal"}`, 100)
	addAnswer(t, env, session.ID, p2, `{"frog":"Amphibian","snake":"Reptile","lion":"Mammal"}`, 100)
	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: true},
		p2: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}
	qScored := fetch(p1)
	if !sameOrder(qScored.Buckets, canonical) {
		t.Errorf("post-score player buckets %v, want canonical %v", qScored.Buckets, canonical)
	}
}

// TestOrderedShuffledForPlayers verifies ticket #211: pre-score, the
// player-facing ordered column of an ordering question is a deterministic
// permutation of the canonical order — the same order for every player and
// every refetch — while the mod's view stays canonical (it is the answer key).
// Once scored, the player's view returns to canonical order, revealing the
// answer the way matching and bucketing do.
func TestOrderedShuffledForPlayers(t *testing.T) {
	env := openSessionTestDB(t)
	gin.SetMode(gin.TestMode)

	ordered := []models.QuestionOrderedItem{
		{Text: "Alabama"},
		{Text: "Alaska"},
		{Text: "Arizona"},
		{Text: "California"},
	}
	qid := createOrderingQuestion(t, env, ordered)
	session, p1, p2 := newStructuredSession(t, env, qid)

	fetch := func(player models.PlayerId) models.QuestionInRound {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: session.ID}}
		c.Request = httptest.NewRequest(http.MethodGet,
			"/gameplay/session/"+session.ID+"/current-question", nil)
		setPlayer(c, player)
		env.GetCurrentQuestion(c)
		var q models.QuestionInRound
		if err := json.Unmarshal(recorder.Body.Bytes(), &q); err != nil {
			t.Fatalf("bad current-question response %q: %v", recorder.Body.String(), err)
		}
		return q
	}

	canonical := make([]string, 0, len(ordered))
	for _, o := range ordered {
		canonical = append(canonical, o.Text)
	}

	// pre-score: players see a permutation of the canonical order, identical
	// across players and across refetches
	q1 := fetch(p1)
	q1again := fetch(p1)
	q2 := fetch(p2)
	if len(q1.Ordered) != len(ordered) {
		t.Fatalf("player ordered = %v, want %d entries", q1.Ordered, len(ordered))
	}
	if !sameStrings(q1.Ordered, canonical) {
		t.Errorf("player ordered %v are not a permutation of canonical %v", q1.Ordered, canonical)
	}
	if !sameOrder(q1.Ordered, q1again.Ordered) {
		t.Errorf("refetch changed the player's ordered order: %v vs %v", q1.Ordered, q1again.Ordered)
	}
	if !sameOrder(q1.Ordered, q2.Ordered) {
		t.Errorf("players saw different ordered orders: %v vs %v", q1.Ordered, q2.Ordered)
	}

	// the mod's view stays canonical — it is the answer key
	qMod := fetch(session.Moderator)
	if !sameOrder(qMod.Ordered, canonical) {
		t.Errorf("mod ordered %v, want canonical %v", qMod.Ordered, canonical)
	}

	// once scored, the player's view returns to canonical (answer reveal)
	addAnswer(t, env, session.ID, p1, `["Alabama","Alaska","Arizona","California"]`, 100)
	addAnswer(t, env, session.ID, p2, `["Alabama","Alaska","Arizona","California"]`, 100)
	req := models.ScoreRequest{RoundIndex: 0, QuestionIndex: 0, Players: map[models.PlayerId]models.CorrectorNot{
		p1: {Correct: true},
		p2: {Correct: true},
	}}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}
	qScored := fetch(p1)
	if !sameOrder(qScored.Ordered, canonical) {
		t.Errorf("post-score player ordered %v, want canonical %v", qScored.Ordered, canonical)
	}
}

func sameOrder(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	sort.Strings(ac)
	sort.Strings(bc)
	return sameOrder(ac, bc)
}

// newRiskyFixture builds a session with one round of a single risky-wager
// question (max wager 10, ticket #295), two players, the (0,0) snapshot set,
// and one answer per player — p1 bets 10, p2 bets 2.5 (a half-point wager).
func newRiskyFixture(t *testing.T, env *Env) (session models.Session, p1 models.PlayerId, p2 models.PlayerId) {
	t.Helper()

	q1 := createQuestion(t, env, "risky?", "answer", "Cat A")
	// mark the question as risky-wager with a 10-point ceiling
	if err := common.Set((*common.Env)(env), common.QuestionTable, q1,
		&models.Question{Question: "risky?", Answer: "answer", RiskyWager: true, MaxWager: 10}); err != nil {
		t.Fatal(err)
	}
	round := models.Round{Name: "R", Questions: []string{q1}, Wagers: []int{0}}
	roundId, _, err := common.Create((*common.Env)(env), common.RoundTable, &round)
	if err != nil {
		t.Fatal(err)
	}
	game := models.Game{Name: "G", Rounds: []string{roundId}, RoundNames: map[string]string{roundId: "R"}}
	gameId, _, err := common.Create((*common.Env)(env), common.GameTable, &game)
	if err != nil {
		t.Fatal(err)
	}

	mod := createPlayer(t, env, "mod")
	p1 = createPlayer(t, env, "team-1")
	p2 = createPlayer(t, env, "team-2")

	sessionId, _, err := common.Create((*common.Env)(env), common.SessionTable,
		&models.Session{Name: "S", GameId: gameId, Moderator: mod})
	if err != nil {
		t.Fatal(err)
	}
	if err := common.IncrementState((*common.Env)(env), sessionId); err != nil {
		t.Fatal(err)
	}
	for _, p := range []models.PlayerId{p1, p2} {
		if err := common.Push((*common.Env)(env), common.SessionTable, sessionId, models.Players, p); err != nil {
			t.Fatal(err)
		}
	}

	if err := common.GetOne((*common.Env)(env), common.SessionTable, sessionId, &session); err != nil {
		t.Fatal(err)
	}
	if err := _setCurrentRound(env, &session, 0, 0); err != nil {
		t.Fatal(err)
	}

	answer := func(player models.PlayerId, wager float64) {
		r := 0
		q := 0
		if _, _, err := common.Create((*common.Env)(env), common.AnswerTable, &models.Answer{
			SessionId: sessionId, RoundIndex: &r, QuestionIndex: &q, PlayerId: player,
			Answer: "guess", Wager: wager,
		}); err != nil {
			t.Fatal(err)
		}
	}
	answer(p1, 10)
	answer(p2, 2.5)

	if err := common.GetOne((*common.Env)(env), common.SessionTable, sessionId, &session); err != nil {
		t.Fatal(err)
	}
	return session, p1, p2
}

// TestScoreQuestionRiskyWager verifies ticket #295: a risky-wager question
// awards +wager for a correct answer and -wager for a wrong one (instead of the
// historical wager-or-zero), using each player's own bet.
func TestScoreQuestionRiskyWager(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newRiskyFixture(t, env)

	req := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true}, // bets 10  -> +10
			p2: {Correct: false}, // bets 2.5 -> -2.5
		},
	}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	scores := scoredAnswersByPlayer(t, env, session.ID)
	if got := scores[p1].PointsAwarded; got != 10 {
		t.Errorf("p1 points = %v, want +10", got)
	}
	if got := scores[p2].PointsAwarded; got != -2.5 {
		t.Errorf("p2 points = %v, want -2.5", got)
	}
	if !scores[p1].Correct {
		t.Errorf("p1 should be correct")
	}
	if scores[p2].Correct {
		t.Errorf("p2 should be incorrect")
	}
}

// TestScoreQuestionRiskyWagerIgnoresOverride verifies that the mod's score
// override is ignored on a risky-wager question — the bet is the player's and
// correctness alone drives the sign (ticket #295).
func TestScoreQuestionRiskyWagerIgnoresOverride(t *testing.T) {
	env := openSessionTestDB(t)
	session, p1, p2 := newRiskyFixture(t, env)

	ten := 99.0
	req := models.ScoreRequest{
		RoundIndex: 0, QuestionIndex: 0,
		Players: map[models.PlayerId]models.CorrectorNot{
			p1: {Correct: true, ScoreOverride: &ten},  // bets 10  -> +10, not +99
			p2: {Correct: false, ScoreOverride: &ten}, // bets 2.5 -> -2.5, not +99
		},
	}
	if err := scoreQuestionTx(env, session, req, 0, 0); err != nil {
		t.Fatal(err)
	}

	scores := scoredAnswersByPlayer(t, env, session.ID)
	if got := scores[p1].PointsAwarded; got != 10 {
		t.Errorf("p1 points = %v, want +10 (override ignored)", got)
	}
	if got := scores[p2].PointsAwarded; got != -2.5 {
		t.Errorf("p2 points = %v, want -2.5 (override ignored)", got)
	}
}

// TestRiskyWagerRangeAndValidation verifies the half-point-step legality rule
// for risky-wager bets (ticket #295).
func TestRiskyWagerRangeAndValidation(t *testing.T) {
	legal := []float64{0, 0.5, 1, 2.5, 10}
	for _, w := range legal {
		if !wagerIsLegalRisky(10, w) {
			t.Errorf("wager %v should be legal for max 10", w)
		}
	}
	illegal := []float64{-0.5, 10.5, 2.3, 0.75}
	for _, w := range illegal {
		if wagerIsLegalRisky(10, w) {
			t.Errorf("wager %v should be illegal for max 10", w)
		}
	}
	if !wagerIsLegalRisky(0, 0) {
		t.Errorf("wager 0 should be legal for max 0")
	}
	if wagerIsLegalRisky(0, 0.5) {
		t.Errorf("wager 0.5 should be illegal for max 0")
	}
}
