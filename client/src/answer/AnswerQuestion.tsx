import React from 'react';
import "./AnswerQuestion.css"
import WagerManager from "./WagerManager"
import LeaveGame from "../lobby/LeaveGame"
import sendData from "../index"

import { Card, Input, Button, Radio, Select, Checkbox, Popover, InputNumber, Slider } from 'antd';
import { QuestionCircleOutlined } from '@ant-design/icons';
import OrderedAnswerList from "./OrderedAnswerList";
import {getPlayerToken} from "../common/playerToken";

const { TextArea } = Input;

const FREEFORM = "freeform"
const MULTIPLE_CHOICE = "multiple_choice"
const MATCHING = "matching"
const BUCKETING = "bucketing"
const ORDERING = "ordering"
const NUMERIC = "numeric"

interface Props {
    question: number | string
    round: number | string
    session_id: string
    player_id: string
    session_state: any
    scored: boolean
    wagers?: number[]
    question_type?: string
    choices?: string[]
    lefts?: string[]
    rights?: string[]
    buckets?: string[]
    items?: string[]
    ordered?: string[]
    // Ticket #295: risky-wager mode — the player bets any amount from 0 up to
    // max_wager (in 0.5-point steps) via a slider instead of the round's
    // fixed wager list.
    risky_wager?: boolean
    max_wager?: number
}

interface State {
    answer: string
    wager: number | string | null
    dirty: boolean
    answered: boolean
    sending: boolean
    selected_choice: string | null
    matches: Record<string, string>
    // Ticket #214: the player's current order for an ordering question —
    // seeded from the shuffled `ordered` prop, changed via OrderedAnswerList.
    order: string[]
    active: boolean
    moneyball: boolean
    // the player's own scored answer for this question, fetched once scored,
    // so the answer box can show the Moneyball outcome
    scored_result: any
}

class AnswerQuestion extends React.Component<Props, State> {

    state: State = {
        answer: "",
        wager: null,
        dirty: false,
        answered: false,
        sending: false,
        selected_choice: null,
        matches: {},
        order: [],
        active: true,
        moneyball: false,
        scored_result: null,
    }

    // Ticket #146: a slow response for a previous question/round must not
    // overwrite the current one (WagerManager pattern). Separate counters per
    // fetch: check_active fires on session_state changes and fetch_scored_result
    // on question/round/scored changes, so they must not invalidate each other.
    activeCounter = 0
    fetchCounter = 0

    componentDidMount() {
        this.check_active()
        if (this.props.scored) {
            this.fetch_scored_result()
        }
    }

    componentDidUpdate(prevProps: Props) {
        if (this.props.session_state !== prevProps.session_state) {
            this.check_active()
        }
        if (this.props.question !== prevProps.question || this.props.round !== prevProps.round) {
            this.setState({ answer: "", dirty: false, answered: false, selected_choice: null, matches: {}, moneyball: false, scored_result: null,
                // Ticket #214: seed the ordering grid from the (shuffled)
                // ordered prop for the new question; a fresh question starts
                // with an empty grid for every other type.
                order: this.props.question_type === ORDERING ? (this.props.ordered || []) : [],
                // Ticket #295: a risky-wager question defaults to betting the
                // full max (the typical finale "bet it all"); a normal
                // question starts with no wager chosen.
                wager: this.props.risky_wager ? this.props.max_wager : null })
            if (this.props.scored) {
                this.fetch_scored_result()
            }
        }
        if (this.props.scored && !prevProps.scored) {
            this.fetch_scored_result()
        }
    }

    // An inactive (left/booted) player can no longer submit; learn the flag
    // from the roster, where the caller's own row carries their player_id.
    // Guarded so a slow response can't set the flag after a newer check.
    check_active = () => {
        this.activeCounter += 1
        const currentCheck = this.activeCounter
        const url = "/gameplay/session/" + this.props.session_id + "/players"
        fetch(url, {headers: {'borttrivia-player-token': getPlayerToken()}})
            .then(response => {
                if (!response.ok) {
                    throw new Error(`Request failed (${response.status} ${response.statusText})`)
                }
                return response.json()
            })
            .then((data: any) => {
                if (currentCheck !== this.activeCounter) {
                    return
                }
                const players = data.players || []
                // The /players roster returns each Player with `id` (the model's
                // json tag), not `player_id` — that field only appears on the
                // /answers response. Look the caller up by `id` so an inactive
                // (booted / left) player is detected (ticket #291).
                const self = players.find((p: any) => p.id === this.props.player_id)
                // Player.Active is `json:"active,omitempty"`, so an inactive
                // player's active is omitted (undefined) rather than false.
                if (self && self.active !== true) {
                    this.setState({active: false})
                }
            })
            .catch((error) => {
                console.error("Failed to check player status:", error)
            })
    }

    set_answer = (event: any) => { this.setState({ answer: event.target.value, dirty: true }) }
    set_wager = (event: any) => { this.setState({ wager: event.target.value, dirty: true }) }
    set_choice = (value: string) => { this.setState({ selected_choice: value, dirty: true }) }
    set_match = (left: string, value: string) => {
        this.setState(prevState => {
            const matches = {...prevState.matches}
            // Matching is one-to-one (ticket #163): a right already assigned to
            // another left moves here, and that other left takes over this
            // left's previous selection (if any) — so no right is ever chosen
            // twice and no assignment is lost.
            if (matches[left] !== value) {
                const previous = matches[left]
                for (const [otherLeft, right] of Object.entries(matches)) {
                    if (otherLeft !== left && right === value) {
                        if (previous !== undefined) {
                            matches[otherLeft] = previous
                        } else {
                            delete matches[otherLeft]
                        }
                        break
                    }
                }
                matches[left] = value
                return {matches, dirty: true}
            }
            return null
        })
    }
    // Bucketing is many-to-one (ticket #164): several items may share a
    // bucket, so assigning a bucket never displaces another item's choice.
    set_bucket = (item: string, value: string) => {
        this.setState(prevState => {
            if (prevState.matches[item] !== value) {
                return {matches: {...prevState.matches, [item]: value}, dirty: true}
            }
            return null
        })
    }
    set_moneyball = (checked: boolean) => { this.setState({ moneyball: checked, dirty: true }) }
    set_order = (order: string[]) => { this.setState({ order, dirty: true }) }
    // Ticket #285: a numeric answer is entered via <InputNumber/>, whose value
    // is a number (or null when cleared); store it as a string so the answer
    // payload stays a plain string like every other type.
    set_numeric_answer = (value: number | null) => {
        this.setState({answer: value === null || value === undefined ? "" : String(value), dirty: true})
    }

    // fetch the player's own scored answer for this question; the Moneyball
    // outcome indicator is derived from it (the flag + points the backend
    // actually awarded). Guarded: two triggers (question/round change and the
    // scored flip) can leave two fetches for different questions in flight, and
    // a slow response for the previous question must not overwrite the current
    // one (ticket #146).
    fetch_scored_result = () => {
        this.fetchCounter += 1
        const currentFetch = this.fetchCounter
        const url = "/gameplay/session/" + this.props.session_id + "/answers"
            + "?round_id=" + this.props.round
            + "&question_id=" + this.props.question
        fetch(url, {headers: {'borttrivia-player-token': getPlayerToken()}})
            .then(response => {
                if (!response.ok) {
                    throw new Error(`Request failed (${response.status} ${response.statusText})`)
                }
                return response.json()
            })
            .then((data: any) => {
                if (currentFetch !== this.fetchCounter) {
                    return
                }
                const team = (data.answers || []).find((t: any) => t.player_id === this.props.player_id)
                const answers = team?.answers || []
                this.setState({scored_result: answers.length > 0 ? answers[answers.length - 1] : null})
            })
            .catch((error) => {
                console.error("Failed to fetch scored answer:", error)
            })
    }

    // Moneyball outcome for the player's own scored answer, per ticket #3:
    // 2X lone correct, normal with one other correct, 0 with two+ others
    // correct, -1X incorrect. A correct answer that pays 0 is a busted bet
    // ("2+ others got it right"), not a missed answer.
    moneyball_status = (): {text: string, emoji: string, success: boolean} | null => {
        const result = this.state.scored_result
        if (!result || !result.use_moneyball) return null
        const wager = result.wager || 0
        // wager > 0 guards the 2X/normal checks: with a 0 wager every award is
        // 0 and would falsely match 2*wager. (The editor rejects wagers <= 0,
        // so this is purely defensive.)
        if (result.correct && wager > 0 && result.points_awarded === 2 * wager) {
            return {text: "Moneyball successful — 2X points!", emoji: "🤑", success: true}
        }
        if (result.correct && wager > 0 && result.points_awarded === wager) {
            return {text: "Moneyball — normal points, no bonus", emoji: "🤑", success: true}
        }
        if (result.correct) {
            return {text: "Moneyball busted — correct, but no payout", emoji: "😞", success: false}
        }
        return {text: "Missed Moneyball — get 'em next time!", emoji: "😞", success: false}
    }

    question_type = () => this.props.question_type || FREEFORM

    sendable = () => {
        if (this.props.scored) return false
        if (this.state.wager === null || !this.state.dirty) return false

        const type = this.question_type()
        if (type === MULTIPLE_CHOICE) {
            return !!this.state.selected_choice
        }
        if (type === MATCHING) {
            return (this.props.lefts || []).every(left => this.state.matches[left])
        }
        if (type === BUCKETING) {
            return (this.props.items || []).every(item => this.state.matches[item])
        }
        if (type === ORDERING) {
            // The grid is always seeded from the shuffled `ordered` prop, so a
            // non-empty order means the question has loaded; wager + dirty are
            // checked above.
            return this.state.order.length > 0
        }
        return this.state.answer !== ""
    }

    handleKeyPress = (event: React.KeyboardEvent) => {
        if (event.key === 'Enter') {
            if (event.altKey) {
                console.log("alt-enter")
            }
            else {
                event.preventDefault()
                this.send()
            }
        }
    }

    build_answer = () => {
        const type = this.question_type()
        if (type === MULTIPLE_CHOICE) {
            return this.state.selected_choice
        }
        if (type === MATCHING || type === BUCKETING) {
            return JSON.stringify(this.state.matches)
        }
        if (type === ORDERING) {
            return JSON.stringify(this.state.order)
        }
        return this.state.answer
    }

    send = () => {
        if (this.sendable() && !this.state.sending) {
            const answer = {
                question_id: this.props.question,
                round_id: this.props.round,
                player_id: this.props.player_id,
                answer: this.build_answer(),
                wager: this.state.wager,
                use_moneyball: this.state.moneyball,
            }

            const url = "/gameplay/session/" + this.props.session_id + "/answer"
            console.log(url)
            console.log(answer)
            // Guard against rapid double-clicks / double Enter: clear `dirty`
            // only on success so a failed send stays retryable (ticket #147).
            this.setState({sending: true})
            sendData(url, "POST", answer)
                .then((data: any) => {
                    this.setState({ dirty: false, answered: true })
                })
                .catch((error: any) => {
                    console.log(error)
                })
                .finally(() => {
                    this.setState({sending: false})
                })
        }
    }

    render() {

        const type = this.question_type()
        const button_class = this.sendable() ? "" : "disabled"
        const send_text = this.state.answered ? "Update" : "Answer"
        const moneyball_status = this.moneyball_status()

        const answer_input = type === MULTIPLE_CHOICE ? (
            <Radio.Group value={this.state.selected_choice}
                         onChange={(event) => this.set_choice(event.target.value)}
                         style={{display: "flex", flexDirection: "column", gap: 8}}>
                {(this.props.choices || []).map((choice, index) => (
                    <Radio key={index} value={choice}> {choice} </Radio>
                ))}
            </Radio.Group>
        ) : type === MATCHING ? (
            <div style={{display: "flex", flexDirection: "column", gap: 8}}>
                {(this.props.lefts || []).map((left, index) => (
                    <div key={index} style={{display: "flex", alignItems: "center", justifyContent: "space-between"}}>
                        <span style={{flexGrow: 1, marginRight: 8}}>{left}</span>
                        <Select style={{width: 180}} placeholder="Match"
                                value={this.state.matches[left]}
                                onChange={(value) => this.set_match(left, value)}
                                options={(this.props.rights || []).map(right => ({value: right, label: right}))}/>
                    </div>
                ))}
            </div>
        ) : type === BUCKETING ? (
            <div style={{display: "flex", flexDirection: "column", gap: 8}}>
                {(this.props.items || []).map((item, index) => (
                    <div key={index} style={{display: "flex", alignItems: "center", justifyContent: "space-between"}}>
                        <span style={{flexGrow: 1, marginRight: 8}}>{item}</span>
                        <Select style={{width: 180}} placeholder="Bucket"
                                value={this.state.matches[item]}
                                onChange={(value) => this.set_bucket(item, value)}
                                options={(this.props.buckets || []).map(bucket => ({value: bucket, label: bucket}))}/>
                    </div>
                ))}
            </div>
        ) : type === ORDERING ? (
            <OrderedAnswerList items={this.state.order} onChange={this.set_order}/>
        ) : type === NUMERIC ? (
            <InputNumber value={this.state.answer === "" ? null : Number(this.state.answer)}
                         onChange={this.set_numeric_answer}
                         onPressEnter={this.handleKeyPress}
                         placeholder="Your answer"
                         style={{width: "100%", fontSize: 16}}/>
        ) : (
            <TextArea placeholder="Your answer" value={this.state.answer}
                onChange={this.set_answer} autoSize={{ minRows: 3 }}
                onPressEnter={this.handleKeyPress} style={{fontSize: 16}} />
        )

        // A player who left the game sees a disabled "You left the game" card.
        if (!this.props.player_id) {
            return null
        }
        if (!this.state.active) {
            return (
                <Card className="answer-card" bodyStyle={{ padding: 15 }}
                      title="You left the game">
                    <p>You are no longer in this game and cannot submit answers.</p>
                    <LeaveGame session_id={this.props.session_id} player_id={this.props.player_id}/>
                </Card>
            )
        }
        return (
            <Card className="answer-card" bodyStyle={{ padding: 15 }}  >
                {answer_input}

                {/* Moneyball opt-in (ticket #3): risk the wager for a 2X payout.
                    Risky-wager questions (ticket #295) already risk the bet, so
                    the two mechanics are not combined. */}
                {!this.props.scored && !this.props.risky_wager ? (
                    <div className="moneyball-row" style={{marginTop: 10}}>
                        <Checkbox checked={this.state.moneyball}
                                  onChange={(event) => this.set_moneyball(event.target.checked)}>
                            🤑 Moneyball
                        </Checkbox>
                        <Popover
                            title="Moneyball rules"
                            content={
                                <div style={{maxWidth: 280}}>
                                    <p style={{marginBottom: 8}}>Risk your wager for a 2× payout</p>
                                    <ul style={{paddingLeft: 18, marginBottom: 0}}>
                                        <li>You alone are correct ➡️ 2× wager</li>
                                        <li>You and one other ➡️ 1× wager</li>
                                        <li>You and 2+ others ➡️ 0× wager</li>
                                        <li>Get it wrong ➡️ -1× wager</li>
                                    </ul>
                                </div>
                            }>
                            <QuestionCircleOutlined style={{marginLeft: 4, color: "#999"}}/>
                        </Popover>
                    </div>
                ) : null}

                {/* Moneyball outcome, shown once the question is scored. */}
                {moneyball_status ? (
                    <div className={"moneyball-outcome " + (moneyball_status.success ? "success" : "missed")}
                         style={{marginTop: 10, fontWeight: "bold"}}>
                        <span style={{fontSize: "1.3em"}}>{moneyball_status.emoji}</span> {moneyball_status.text}
                    </div>
                ) : null}

                <div className="answer-footer">
                    {/* Ticket #295: risky-wager — the player bets any amount from
                        0 up to max_wager (0.5 steps) via a slider instead of the
                        round's fixed wager list. */}
                    {this.props.risky_wager ? (
                        <div style={{flexGrow: 1, marginRight: 8}}>
                            <Slider min={0} max={this.props.max_wager || 0} step={0.5}
                                    value={typeof this.state.wager === "number" ? this.state.wager : 0}
                                    onChange={(value) => this.setState({wager: value, dirty: true})}
                                    marks={{0: "0", [(this.props.max_wager || 0)]: String(this.props.max_wager)}}/>
                            <div style={{fontSize: 12, color: "#888", textAlign: "center"}}>
                                Bet: {this.state.wager} — {this.state.wager >= 0 && this.props.max_wager !== 0 ? "+" : ""}{this.state.wager} if right, −{this.state.wager} if wrong
                            </div>
                        </div>
                    ) : type === ORDERING ? (
                        // Ticket #311: an ordering question is a free bet — the
                        // player wagers any non-negative amount instead of
                        // picking from the round's fixed wager list, which a
                        // short round may have exhausted down to the default 1.
                        // Scoring pays +bet if right and nothing if wrong —
                        // unless the player opts into moneyball, which pays
                        // −bet when wrong.
                        <div style={{flexGrow: 1, marginRight: 8}}>
                            <InputNumber min={0} step={0.5} placeholder="Any amount"
                                         value={typeof this.state.wager === "number" ? this.state.wager : null}
                                         onChange={(value) => this.setState({wager: typeof value === "number" ? value : null, dirty: true})}
                                         onPressEnter={this.handleKeyPress}
                                         addonBefore="Bet" style={{width: 180}}/>
                        </div>
                    ) : (
                        <WagerManager session_id={this.props.session_id} player_id={this.props.player_id}
                            round_id={this.props.round} wager={this.state.wager} select={this.set_wager}
                            question_id={this.props.question} all_wagers={this.props.wagers}/>
                    )}
                    <Button type="primary" className={button_class}
                        onClick={this.send} disabled={!this.sendable() || this.state.sending}> {send_text} </Button>
                </div>
            </Card>
        );
    }
}

export default AnswerQuestion;
