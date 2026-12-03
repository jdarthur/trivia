package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/jdarthur/trivia/common"
	"github.com/jdarthur/trivia/models"
)

func (e *Env) AnswerQuestion(c *gin.Context) {
	sessionId := c.Param("id")

	var answer models.Answer
	err := c.ShouldBind(&answer)
	if err != nil {
		common.Respond(c, nil, err)
		return
	}

	// The actor is the server-verified caller, never the body's player_id — so
	// a caller cannot submit or overwrite an answer (or choose a wager /
	// moneyball) on behalf of another player.
	answer.PlayerId = models.PlayerId(common.GetPlayerId(c))

	if answer.Correct == true {
		common.Respond(c, nil, models.AttemptedToSetError{IllegalField: models.Correct, Value: answer.Correct})
		return
	}

	var session models.Session
	err = common.GetOne((*common.Env)(e), common.SessionTable, sessionId, &session)
	if err != nil {
		common.Respond(c, nil, err)
		return
	}

	if !playerInSession(e, sessionId, answer.PlayerId) {
		common.Respond(c, nil, PlayerNotInSessionError{PlayerId: answer.PlayerId, SessionId: sessionId})
		return
	}

	active, err := playerIsActive(e, sessionId, answer.PlayerId)
	if err != nil {
		common.Respond(c, nil, err)
		return
	}
	if !active {
		common.Respond(c, nil, PlayerInactiveError{PlayerId: answer.PlayerId, SessionId: sessionId})
		return
	}

	err = checkValidRoundAndQuestionIndex(session, *answer.RoundIndex, *answer.QuestionIndex)
	if err != nil {
		common.Respond(c, nil, err)
		return
	}

	if session.Rounds[*answer.RoundIndex].Questions[*answer.QuestionIndex].Scored {
		common.Respond(c, nil, QuestionAlreadyScoredError{QuestionIndex: *answer.QuestionIndex, RoundIndex: *answer.RoundIndex})
		return
	}

	// Matching is one-to-one (ticket #163) and bucketing is many-to-one
	// (ticket #164): reject an answer that isn't a complete, valid mapping
	// before it is stored.
	question := session.Rounds[*answer.RoundIndex].Questions[*answer.QuestionIndex]
	if question.QuestionType == "matching" {
		if err := validateMatchingAnswer(question, answer.Answer); err != nil {
			common.Respond(c, nil, err)
			return
		}
	}
	if question.QuestionType == "bucketing" {
		if err := validateBucketingAnswer(question, answer.Answer); err != nil {
			common.Respond(c, nil, err)
			return
		}
	}
	if question.QuestionType == "ordering" {
		if err := validateOrderingAnswer(question, answer.Answer); err != nil {
			common.Respond(c, nil, err)
			return
		}
	}
	if question.QuestionType == "numeric" {
		if err := validateNumericAnswer(question, answer.Answer); err != nil {
			common.Respond(c, nil, err)
			return
		}
	}

	// Ticket #295: a risky-wager question lets the player bet any amount from
	// 0 up to the question's max_wager (in 0.5-point steps), instead of
	// choosing from the round's fixed wager list.
	if question.RiskyWager {
		if !wagerIsLegalRisky(question.MaxWager, answer.Wager) {
			common.Respond(c, nil, IllegalWagerError{Wager: answer.Wager, PlayerId: answer.PlayerId, AvailableWagers: riskyWagerRange(question.MaxWager)})
			return
		}
	} else if question.QuestionType == "ordering" {
		// Ticket #311: an ordering question is a free bet — the player wagers
		// any non-negative amount instead of picking from the round's fixed
		// wager list, which a short round may have already exhausted down to
		// the default 1. Scoring still pays +wager / 0, so the bet is real
		// points the mod sees on the scorer card and can override. The >= form
		// also rejects NaN and negative zero, which would otherwise slip past
		// a plain `< 0` check.
		if !(answer.Wager >= 0) {
			common.Respond(c, nil, IllegalWagerError{Wager: answer.Wager, PlayerId: answer.PlayerId, AvailableWagers: []float64{}})
			return
		}
	} else {
		availableWagers, err := getWagers(e, session, *answer.RoundIndex, answer.PlayerId)
		if err != nil {
			common.Respond(c, nil, err)
			return
		}

		if !wagerIsLegal(availableWagers, answer.Wager) {
			common.Respond(c, nil, IllegalWagerError{Wager: answer.Wager, PlayerId: answer.PlayerId, AvailableWagers: intsToFloats(availableWagers)})
			return
		}
	}

	answer.SessionId = sessionId
	answerId, createDate, err := common.Create((*common.Env)(e), common.AnswerTable, &answer)
	if err != nil {
		fmt.Println(err)
	}
	//set these new items so that they appear in the API response
	answer.ID = answerId
	answer.CreateDate = createDate

	if err == nil {
		err = common.IncrementState((*common.Env)(e), sessionId)
	}

	common.Respond(c, answer, err)
}

// validateMatchingAnswer enforces the one-to-one shape of a matching answer
// (ticket #163): the answer must be a JSON object with exactly one entry per
// question left, each value must be one of the question's rights, and no right
// may be chosen more than once. Anything else is rejected with
// InvalidMatchingAnswerError instead of being stored as a certain miss.
func validateMatchingAnswer(question models.QuestionInRound, answer string) error {
	var mapping map[string]string
	if err := json.Unmarshal([]byte(answer), &mapping); err != nil {
		return InvalidMatchingAnswerError{Answer: answer, Reason: "answer must be a JSON object mapping each left to a right"}
	}

	lefts := make(map[string]bool, len(question.Lefts))
	for _, left := range question.Lefts {
		lefts[left] = true
	}
	rights := make(map[string]bool, len(question.Rights))
	for _, right := range question.Rights {
		rights[right] = true
	}

	// JSON object keys are unique, so len(mapping) == len(lefts) plus every
	// key being a known left means the mapping covers exactly the lefts.
	if len(mapping) != len(question.Lefts) {
		return InvalidMatchingAnswerError{Answer: answer, Reason: "answer must map every left to exactly one right"}
	}
	rightSeen := make(map[string]bool, len(question.Rights))
	for left, right := range mapping {
		if !lefts[left] {
			return InvalidMatchingAnswerError{Answer: answer, Reason: "answer contains an unknown left: " + left}
		}
		if !rights[right] {
			return InvalidMatchingAnswerError{Answer: answer, Reason: "answer contains an unknown right: " + right}
		}
		if rightSeen[right] {
			return InvalidMatchingAnswerError{Answer: answer, Reason: "each right may be chosen only once"}
		}
		rightSeen[right] = true
	}
	return nil
}

// validateBucketingAnswer enforces the many-to-one shape of a bucketing answer
// (ticket #164): the answer must be a JSON object with exactly one entry per
// question item, each key must be one of the question's items, and each value
// must be one of the question's buckets. A bucket may be reused — bucketing
// is many-to-one, unlike matching. Anything else is rejected with
// InvalidBucketingAnswerError instead of being stored as a certain miss.
func validateBucketingAnswer(question models.QuestionInRound, answer string) error {
	var mapping map[string]string
	if err := json.Unmarshal([]byte(answer), &mapping); err != nil {
		return InvalidBucketingAnswerError{Answer: answer, Reason: "answer must be a JSON object mapping each item to a bucket"}
	}

	items := make(map[string]bool, len(question.Items))
	for _, item := range question.Items {
		items[item] = true
	}
	buckets := make(map[string]bool, len(question.Buckets))
	for _, bucket := range question.Buckets {
		buckets[bucket] = true
	}

	// JSON object keys are unique, so len(mapping) == len(items) plus every
	// key being a known item means the mapping covers exactly the items.
	if len(mapping) != len(question.Items) {
		return InvalidBucketingAnswerError{Answer: answer, Reason: "answer must map every item to exactly one bucket"}
	}
	for item, bucket := range mapping {
		if !items[item] {
			return InvalidBucketingAnswerError{Answer: answer, Reason: "answer contains an unknown item: " + item}
		}
		if !buckets[bucket] {
			return InvalidBucketingAnswerError{Answer: answer, Reason: "answer contains an unknown bucket: " + bucket}
		}
	}
	return nil
}

// validateOrderingAnswer enforces the permutation shape of an ordering answer
// (ticket #212): the answer must be a JSON array of the question's Ordered
// item texts, with every item appearing exactly once — a permutation, in the
// player's final order. A JSON array of the right length whose elements are
// all known items and none repeated is necessarily a full permutation, so the
// three checks below cover it. Anything else is rejected with
// InvalidOrderingAnswerError instead of being stored as a certain miss.
func validateOrderingAnswer(question models.QuestionInRound, answer string) error {
	var order []string
	if err := json.Unmarshal([]byte(answer), &order); err != nil {
		return InvalidOrderingAnswerError{Answer: answer, Reason: "answer must be a JSON array of item texts in order"}
	}

	canonical := make(map[string]bool, len(question.Ordered))
	for _, item := range question.Ordered {
		canonical[item] = true
	}
	if len(order) != len(question.Ordered) {
		return InvalidOrderingAnswerError{Answer: answer, Reason: "answer must include every item exactly once"}
	}
	seen := make(map[string]bool, len(order))
	for _, item := range order {
		if !canonical[item] {
			return InvalidOrderingAnswerError{Answer: answer, Reason: "answer contains an unknown item: " + item}
		}
		if seen[item] {
			return InvalidOrderingAnswerError{Answer: answer, Reason: "each item may appear only once"}
		}
		seen[item] = true
	}
	return nil
}

// validateNumericAnswer enforces the numeric shape of a numeric answer
// (ticket #285): the answer must be a valid number. Empty and non-numeric
// answers are rejected with InvalidNumericAnswerError instead of being stored
// as a certain miss.
func validateNumericAnswer(question models.QuestionInRound, answer string) error {
	if answer == "" {
		return InvalidNumericAnswerError{Answer: answer, Reason: "answer must be a number"}
	}
	if _, err := strconv.ParseFloat(answer, 64); err != nil {
		return InvalidNumericAnswerError{Answer: answer, Reason: "answer must be a number"}
	}
	return nil
}

func (e *Env) GetWagers(c *gin.Context) {
	sessionId := c.Param("id")
	playerId := common.GetPlayerId(c)
	r := c.Query("round_id")

	roundIndex, err := strconv.Atoi(r)
	if err != nil {
		common.Respond(c, nil, InvalidRoundIndexError{RoundIndex: r})
		return
	}

	var session models.Session
	err = common.GetOne((*common.Env)(e), common.SessionTable, sessionId, &session)
	if err != nil {
		common.Respond(c, nil, err)
		return
	}

	wagers, err := getWagers(e, session, roundIndex, models.PlayerId(playerId))
	common.Respond(c, wagers, err)
}

// getWagers returns the wagers a player may still choose from for a round:
// the round's wager list minus the wager of the player's latest answer to
// each already-scored question in that round. Scored questions are the
// session_question rows flagged scored; answers live in the answer table.
func getWagers(e *Env, session models.Session, roundIndex int, playerId models.PlayerId) ([]int, error) {
	if roundIndex >= len(session.Rounds) {
		return nil, InvalidRoundIndexError{RoundIndex: roundIndex}
	}

	round := session.Rounds[roundIndex]
	allWagers := make([]int, len(round.Wagers))
	copy(allWagers, round.Wagers)

	rows, err := e.Db.Query(`SELECT a.wager
		FROM session_question sq
		JOIN answer a ON a.session_id = sq.session_id
			AND a.round_index = sq.round_index
			AND a.question_index = sq.question_index
		WHERE sq.session_id = ? AND sq.round_index = ? AND sq.scored = 1
			AND a.player_id = ?
			AND a.id = (
				SELECT a2.id FROM answer a2
				WHERE a2.session_id = a.session_id
					AND a2.round_index = a.round_index
					AND a2.question_index = a.question_index
					AND a2.player_id = a.player_id
				ORDER BY a2.rowid DESC LIMIT 1
			)`,
		session.ID, roundIndex, string(playerId))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		// The wager column is REAL (fractional wagers exist since #295), so it
		// must scan into a float — scanning an int errors on any 7.5-style
		// wager and silently blanks the wager picker for the whole round.
		var wager float64
		if err := rows.Scan(&wager); err != nil {
			return nil, err
		}
		// A used wager consumes a pool entry only when it is an exact integer:
		// a fractional bet (risky-wager half-steps, #295; ordering free bets,
		// #311) matches no pool entry and removes nothing.
		if wager == math.Trunc(wager) {
			allWagers = remove(allWagers, int(wager))
		}
	}
	return allWagers, rows.Err()
}

func (e *Env) GetAnswers(c *gin.Context) {
	answers, err := getAnswers(e, c)
	common.Respond(c, answers, err)
}

func getAnswers(e *Env, c *gin.Context) (interface{}, error) {
	sessionId := c.Param("id")
	callerPlayerId := common.GetPlayerId(c)
	roundIndex, questionIndex, err := parseRoundAndQuestion(c)
	if err != nil {
		return nil, err
	}

	var session models.Session
	err = common.GetOne((*common.Env)(e), common.SessionTable, sessionId, &session)
	if err != nil {
		return nil, err
	}

	//error on out-of-range round/question index
	if roundIndex >= len(session.Rounds) {
		return nil, InvalidRoundIndexError{RoundIndex: roundIndex}
	}
	if questionIndex >= len(session.Rounds[roundIndex].Questions) {
		return nil, InvalidQuestionIndexError{QuestionIndex: questionIndex}
	}

	if models.PlayerId(callerPlayerId) == session.Moderator {
		return getAnswersAsMod(e, session, roundIndex, questionIndex)
	}

	question := session.Rounds[roundIndex].Questions[questionIndex]
	if question.Scored {
		return getAnswersScored(e, session, roundIndex, questionIndex, models.PlayerId(callerPlayerId))
	}

	return getAnswersUnscored(e, session, roundIndex, questionIndex, models.PlayerId(callerPlayerId))
}

func parseRoundAndQuestion(c *gin.Context) (roundIndex int, questionIndex int, err error) {
	r := c.Query("round_id")
	q := c.Query("question_id")

	roundIndex, err = strconv.Atoi(r)
	if err != nil {
		return 0, 0, InvalidRoundIndexError{RoundIndex: r}
	}

	questionIndex, err = strconv.Atoi(q)
	if err != nil {
		return 0, 0, InvalidQuestionIndexError{QuestionIndex: q}
	}
	return roundIndex, questionIndex, nil
}

// playerAnsweredQuestion reports whether the player has submitted any answer
// for this question.
func playerAnsweredQuestion(e *Env, sessionId string, roundIndex int, questionIndex int, playerId models.PlayerId) (bool, error) {
	var n int
	err := e.Db.QueryRow(`SELECT count(*) FROM answer
		WHERE session_id = ? AND round_index = ? AND question_index = ? AND player_id = ?`,
		sessionId, roundIndex, questionIndex, string(playerId)).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// scanAnswerRow scans one row of the answer table into a models.Answer.
func scanAnswerRow(s rowScanner) (models.Answer, error) {
	var m models.Answer
	var createDate string
	var roundIndex, questionIndex sql.NullInt64
	var playerId string
	var correct, useMoneyball int
	err := s.Scan(&m.ID, &createDate, &m.SessionId, &roundIndex, &questionIndex, &playerId,
		&m.Answer, &m.Wager, &useMoneyball, &correct, &m.PointsAwarded)
	if err != nil {
		return m, err
	}
	m.CreateDate = common.ParseTime(createDate)
	m.RoundIndex = intPtr(roundIndex)
	m.QuestionIndex = intPtr(questionIndex)
	m.PlayerId = models.PlayerId(playerId)
	m.UseMoneyball = useMoneyball == 1
	m.Correct = correct == 1
	return m, nil
}

// rowScanner is satisfied by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...interface{}) error
}

func intPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// answersForQuestion returns every answer submitted for this question,
// oldest first.
func answersForQuestion(e *Env, sessionId string, roundIndex int, questionIndex int) ([]models.Answer, error) {
	rows, err := e.Db.Query(`SELECT id, create_date, session_id, round_index, question_index,
		player_id, answer, wager, use_moneyball, correct, points_awarded
		FROM answer
		WHERE session_id = ? AND round_index = ? AND question_index = ?
		ORDER BY rowid`, sessionId, roundIndex, questionIndex)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	answers := make([]models.Answer, 0)
	for rows.Next() {
		a, err := scanAnswerRow(rows)
		if err != nil {
			return nil, err
		}
		answers = append(answers, a)
	}
	return answers, rows.Err()
}

// latestAnswersForQuestion returns the newest answer per player for this
// question — the one scoring reads and wagers deduct from.
func latestAnswersForQuestion(e *Env, sessionId string, roundIndex int, questionIndex int) ([]models.Answer, error) {
	rows, err := e.Db.Query(`SELECT a.id, a.create_date, a.session_id, a.round_index, a.question_index,
		a.player_id, a.answer, a.wager, a.use_moneyball, a.correct, a.points_awarded
		FROM answer a
		WHERE a.session_id = ? AND a.round_index = ? AND a.question_index = ?
			AND a.id = (
				SELECT a2.id FROM answer a2
				WHERE a2.session_id = a.session_id
					AND a2.round_index = a.round_index
					AND a2.question_index = a.question_index
					AND a2.player_id = a.player_id
				ORDER BY a2.rowid DESC LIMIT 1
			)
		ORDER BY a.player_id`, sessionId, roundIndex, questionIndex)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	answers := make([]models.Answer, 0)
	for rows.Next() {
		a, err := scanAnswerRow(rows)
		if err != nil {
			return nil, err
		}
		answers = append(answers, a)
	}
	return answers, rows.Err()
}

func getAnswersUnscored(e *Env, session models.Session, roundIndex int, questionIndex int, callerPlayerId models.PlayerId) (models.AnswersResponseUnscored, error) {
	players, err := getPlayersInSession(e, session.ID)
	if err != nil {
		return models.AnswersResponseUnscored{}, err
	}

	var answers models.AnswersResponseUnscored
	for _, player := range players {

		thisPlayerId := models.PlayerId(player.ID)

		var p models.AnswerUnscored
		if thisPlayerId == callerPlayerId {
			p.PlayerId = thisPlayerId
		}
		p.TeamName = player.TeamName
		p.Icon = player.Icon
		p.Active = player.Active

		answered, err := playerAnsweredQuestion(e, session.ID, roundIndex, questionIndex, thisPlayerId)
		if err != nil {
			return models.AnswersResponseUnscored{}, err
		}
		p.Answered = answered

		answers.Answers = append(answers.Answers, p)
	}

	return answers, nil
}

func getAnswersScored(e *Env, session models.Session, roundIndex int, questionIndex int, callerPlayerId models.PlayerId) (models.AnswersResponseScored, error) {
	players, err := getPlayersInSession(e, session.ID)
	if err != nil {
		return models.AnswersResponseScored{}, err
	}
	allAnswers, err := answersForQuestion(e, session.ID, roundIndex, questionIndex)
	if err != nil {
		return models.AnswersResponseScored{}, err
	}
	reactions, err := answerReactionsForQuestion(e, session.ID, roundIndex, questionIndex, callerPlayerId)
	if err != nil {
		return models.AnswersResponseScored{}, err
	}
	var response models.AnswersResponseScored
	response.Scored = true
	for _, player := range players {
		var team models.ScoredTeam
		playerId := models.PlayerId(player.ID)

		if callerPlayerId == playerId {
			team.PlayerId = playerId
		}

		team.Icon = player.Icon
		team.TeamName = player.TeamName
		team.Active = player.Active

		for _, answer := range allAnswers {
			if answer.PlayerId != playerId {
				continue
			}
			var a models.ScoredAnswer
			a.Answer = answer.Answer
			a.Wager = answer.Wager
			a.UseMoneyball = answer.UseMoneyball
			a.Correct = answer.Correct
			a.PointsAwarded = answer.PointsAwarded
			a.AnswerId = answer.ID
			if ra, ok := reactions[answer.ID]; ok {
				a.Reactions = ra.summary()
				a.MyReaction = ra.myReaction
			} else {
				a.Reactions = make(map[string]models.ReactionSummary)
			}
			team.Answers = append(team.Answers, a)
		}

		response.Answers = append(response.Answers, team)

	}

	return response, nil
}

type AnswersAsMod struct {
	Scored  bool                    `json:"scored"`
	Answers []IndividualAnswerAsMod `json:"answers"`
}

type IndividualAnswerAsMod struct {
	PlayerId models.PlayerId `json:"player_id"`
	TeamName string          `json:"team_name"`
	Answered bool            `json:"answered"`
	Active   bool            `json:"active,omitempty"`
	Answers  []models.Answer `json:"answers"`
}

func getAnswersAsMod(e *Env, session models.Session, roundIndex int, questionIndex int) (AnswersAsMod, error) {
	var answers AnswersAsMod
	answers.Answers = make([]IndividualAnswerAsMod, 0)

	snapshot, err := sessionQuestionSnapshot(e, session.ID, roundIndex, questionIndex)
	if err != nil {
		return answers, err
	}
	answers.Scored = snapshot.Scored

	players, err := getPlayersInSession(e, session.ID)
	if err != nil {
		return answers, err
	}

	allAnswers, err := answersForQuestion(e, session.ID, roundIndex, questionIndex)
	if err != nil {
		return answers, err
	}

	// The mod is a player in the session too, so their view carries the same
	// reaction data as the scored player view (ticket #156): the aggregated
	// emoji counts plus the mod's own reaction, keyed by answer id.
	reactions, err := answerReactionsForQuestion(e, session.ID, roundIndex, questionIndex, session.Moderator)
	if err != nil {
		return answers, err
	}

	for _, player := range players {
		playerId := models.PlayerId(player.ID)

		var teamAnswer IndividualAnswerAsMod
		teamAnswer.PlayerId = playerId
		teamAnswer.TeamName = player.TeamName
		teamAnswer.Active = player.Active
		teamAnswer.Answers = make([]models.Answer, 0)

		for _, individualAnswer := range allAnswers {
			if individualAnswer.PlayerId != playerId {
				continue
			}
			individualAnswer.AnswerId = individualAnswer.ID
			if ra, ok := reactions[individualAnswer.ID]; ok {
				individualAnswer.Reactions = ra.summary()
				individualAnswer.MyReaction = ra.myReaction
			}
			teamAnswer.Answers = append(teamAnswer.Answers, individualAnswer)
		}
		teamAnswer.Answered = len(teamAnswer.Answers) > 0

		answers.Answers = append(answers.Answers, teamAnswer)
	}

	return answers, nil
}

func playerInSession(e *Env, sessionId string, target models.PlayerId) bool {
	var n int
	err := e.Db.QueryRow(`SELECT count(*) FROM session_player
		WHERE session_id = ? AND player_id = ?`, sessionId, string(target)).Scan(&n)
	if err != nil {
		return false
	}
	return n > 0
}

// playerIsActive reports whether the membership row exists and is active. An
// inactive row still exists (it is not hard-removed), so the caller must check
// membership separately.
func playerIsActive(e *Env, sessionId string, target models.PlayerId) (bool, error) {
	var active int
	err := e.Db.QueryRow(`SELECT active FROM session_player
		WHERE session_id = ? AND player_id = ?`, sessionId, string(target)).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return active == 1, nil
}

func wagerIsLegal(legalWagers []int, wager float64) bool {
	for _, legalWager := range legalWagers {
		if float64(legalWager) == wager {
			return true
		}
	}
	return false
}

// wagerIsLegalRisky reports whether a risky-wager bet (ticket #295) is legal:
// it must be within [0, maxWager] and a multiple of 0.5 (the half-point step
// the client slider uses). A non-multiple (e.g. 2.3) is rejected.
func wagerIsLegalRisky(maxWager float64, wager float64) bool {
	if wager < 0 || wager > maxWager {
		return false
	}
	return math.Mod(wager*2, 1) == 0
}

// riskyWagerRange is the ordered list of legal risky-wager bets (0 .. max, in
// 0.5 steps), used to describe the allowed range in an IllegalWagerError.
func riskyWagerRange(maxWager float64) []float64 {
	values := make([]float64, 0, int(maxWager*2)+1)
	for w := float64(0); w <= maxWager; w += 0.5 {
		values = append(values, w)
	}
	return values
}

// intsToFloats converts the round's fixed-wager list ([]int) to the float64
// slice IllegalWagerError carries, now that wagers may be fractional (ticket
// #295).
func intsToFloats(values []int) []float64 {
	out := make([]float64, len(values))
	for i, v := range values {
		out[i] = float64(v)
	}
	return out
}

// remove wager from slice by value
func remove(slice []int, valueToRemove int) []int {
	for i, value := range slice {
		if value == valueToRemove {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}

// questionSnapshot is the session_question row for one question.
type questionSnapshot struct {
	QuestionId    string
	Category      string
	Question      string
	Answer        string
	ScoringNoteId string
	ScoringNote   string
	Scored        bool
	RiskyWager    bool
	MaxWager      float64
}

func sessionQuestionSnapshot(e *Env, sessionId string, roundIndex int, questionIndex int) (questionSnapshot, error) {
	var s questionSnapshot
	var scored, riskyWager int
	err := e.Db.QueryRow(`SELECT question_id, category, question, answer, scoring_note_id,
		scoring_note, scored, risky_wager, max_wager FROM session_question
		WHERE session_id = ? AND round_index = ? AND question_index = ?`,
		sessionId, roundIndex, questionIndex).Scan(
		&s.QuestionId, &s.Category, &s.Question, &s.Answer, &s.ScoringNoteId, &s.ScoringNote, &scored, &riskyWager, &s.MaxWager)
	if errors.Is(err, sql.ErrNoRows) {
		return s, InvalidQuestionIndexError{QuestionIndex: questionIndex}
	}
	if err != nil {
		return s, err
	}
	s.Scored = scored == 1
	s.RiskyWager = riskyWager == 1
	return s, nil
}
