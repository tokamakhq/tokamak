package modelrouter

import (
	"bytes"
	"encoding/json"
)

// TierQuestionID is the key the tier question is asked under. TypeSafe does
// not send question ids to the model, so the name is only ours.
const TierQuestionID = "tier"

// tierInstructions is the Choice question. The wording matters: "cheapest
// one that would answer well" is what made the classifier prefer the lower of
// two adequate tiers, and the follow-up clause is what made a bare "continue"
// inherit the difficulty of the conversation it continues.
const tierInstructions = "Which model tier is the cheapest one that would answer the `request` well? " +
	"The `request` may be a short follow-up; judge it in the context of the `earlier_requests` " +
	"from the same conversation."

// TaskQuestionID is the key the kind-of-work question is asked under.
const TaskQuestionID = "task"

// taskInstructions is the kind-of-work Choice. "The work the user wants done,
// not the subject they mention" is TypeSafe's advice for routing questions (a
// request that mentions React while asking for a SQL query is SQL work), and
// the follow-up clause is the tier question's.
const taskInstructions = "What kind of work does the `request` mainly ask for? Judge the work the user wants done, " +
	"not the subject they mention. The `request` may be a short follow-up; judge it in the context of the " +
	"`earlier_requests` from the same conversation."

// CorrectionQuestionID is the key the correction question is asked under.
const CorrectionQuestionID = "correction"

// correctionInstructions is the Noul asked on a follow-up: does the person
// say the previous answer failed? It flagged 18 of 18 labelled follow-ups
// correctly (eval4), including "try again" and a
// Vietnamese "still broken, fix it", and none of the accepting or extending
// ones ("thanks, that worked", "now add tests").
const correctionInstructions = "Is the `request` a complaint, correction or retry because an earlier answer in this " +
	"conversation (see `earlier_requests`) was wrong, incomplete or did not work?"

// SystemOneRequest is the body of POST /v1/systemone
// (docs.typesafe.ai/api): one state evaluated against named questions.
type SystemOneRequest struct {
	State     State                     `json:"state"`
	Model     string                    `json:"model"`
	Questions map[string]ChoiceQuestion `json:"questions"`
}

// ChoiceQuestion picks one option from Criteria. With Type "noul" it is a
// yes/no statement instead, answered with the probability that it is true,
// and Criteria describes the two outcomes.
type ChoiceQuestion struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     OrderedCriteria `json:"criteria"`
}

// Criterion is one option of a Choice and the rubric that describes it.
type Criterion struct {
	Option      string
	Description string
}

// OrderedCriteria marshals as a JSON object whose keys keep the tier order.
// A Go map would sort them alphabetically, and the classifier reads the
// options in the order they are written — cheapest first is part of the
// question.
type OrderedCriteria []Criterion

func (c OrderedCriteria) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, cr := range c {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(cr.Option)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(cr.Description)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// TierQuestion builds the Choice over a policy's tiers.
func TierQuestion(tiers []Tier) ChoiceQuestion {
	criteria := make(OrderedCriteria, 0, len(tiers))
	for _, t := range tiers {
		criteria = append(criteria, Criterion{Option: t.Name, Description: t.Description})
	}
	return ChoiceQuestion{Type: "choice", Instructions: tierInstructions, Criteria: criteria}
}

// TaskQuestion builds the Choice over a policy's kinds of work.
func TaskQuestion(tasks []Task) ChoiceQuestion {
	criteria := make(OrderedCriteria, 0, len(tasks))
	for _, t := range tasks {
		criteria = append(criteria, Criterion{Option: t.Name, Description: t.Description})
	}
	return ChoiceQuestion{Type: "choice", Instructions: taskInstructions, Criteria: criteria}
}

// CorrectionQuestion builds the Noul that flags a follow-up correcting an
// earlier answer. A Noul's criteria describe its two outcomes.
func CorrectionQuestion() ChoiceQuestion {
	return ChoiceQuestion{Type: "noul", Instructions: correctionInstructions, Criteria: OrderedCriteria{
		{Option: "true", Description: "The user says the previous answer failed, was wrong, misunderstood them, or asks to redo it"},
		{Option: "false", Description: "The user continues, accepts, extends or asks something new"},
	}}
}

// SystemOneResponse is the part of the answer the router reads.
type SystemOneResponse struct {
	Model   string                  `json:"model"`
	Answers map[string]ChoiceAnswer `json:"answers"`
	Usage   struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// ChoiceAnswer is one answer: for a Choice, the chosen option, a probability
// per option and a confidence derived from their spread; for a Noul, the
// probability that the statement is true.
type ChoiceAnswer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities"`
	Confidence    float64            `json:"confidence"`
	Noul          *float64           `json:"noul,omitempty"`
}
