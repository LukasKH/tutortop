package app

import (
	"errors"
	"fmt"
	"strings"

	"github.com/LukasKH/tutortop/internal/agent/threads"
	"github.com/LukasKH/tutortop/internal/workspace"
)

// Feedback is what the learner says about a lesson or exercise they just
// finished: any of the default chips, optionally their own words, and whether
// to regenerate already-written unsolved lessons and exercises once the
// planning tutor updates their notes.
type Feedback struct {
	Chips      []FeedbackChip `json:"chips"`
	Text       string         `json:"text"`
	Regenerate bool           `json:"regenerate"`
}

// FeedbackChip is one tap of "How was this?".
type FeedbackChip string

const (
	FeedbackTooTechnical    FeedbackChip = "tooTechnical"
	FeedbackClear           FeedbackChip = "clear"
	FeedbackTooLong         FeedbackChip = "tooLong"
	FeedbackRightLength     FeedbackChip = "rightLength"
	FeedbackTooEasy         FeedbackChip = "tooEasy"
	FeedbackTooHard         FeedbackChip = "tooHard"
	FeedbackMoreComparisons FeedbackChip = "moreComparisons"
)

// sendFeedback tells the planning tutor what the learner thought of what
// (`the exercise “…”`), so it updates their preferences. When fb.Regenerate is
// set, the app immediately clears already-written unsolved lessons (keeping
// keepLessonID) and exercises and queues replacement writers that wait for the
// planning tutor to finish updating NOTES.md before starting. It fails without
// clearing if the tutor can't take the message, so the learner can send it again.
func sendFeedback(agents *threads.Agents, writers *threads.Writers, w *workspace.Workspace, what, keepLessonID string, fb Feedback) error {
	said, err := fb.sentences(w.PriorKnowledge())
	if err != nil {
		return err
	}
	shown := "Your feedback on " + what + ": " + said
	rewriteNote := "Lessons and tasks written from now on follow them, so don't rewrite ones already written, and don't write lessons or tasks yourself."
	if fb.Regenerate {
		shown += " Regenerating unsolved lessons and exercises."
		rewriteNote = "Once you finish updating NOTES.md (and task_defaults), the app will regenerate already-written unsolved lessons and exercises for you, so don't write lessons or tasks yourself."
	}
	msg := threads.Message{
		Role:  workspace.RoleNotice,
		Shown: shown,
		Agent: fmt.Sprintf("[app] My feedback on %s: %s "+
			"Turn it into my preferences: update NOTES.md with how I want lessons and exercises written (style, length, analogies), "+
			"and update task_defaults if I want tasks of another size. %s Reply in one sentence at most.", what, said, rewriteNote),
	}
	if !fb.Regenerate {
		return agents.TrySend(w, workspace.PlanThread, msg)
	}
	why := "The learner gave feedback and asked to regenerate unsolved lessons and exercises to match their updated preferences in NOTES.md."
	return writers.RewriteAfter(w, msg, keepLessonID, why)
}

// sentences is the feedback in the learner's words, one sentence per chip,
// then their own text. known is what the learner already knows, for
// comparisons; "" if the mission doesn't say.
func (fb Feedback) sentences(known string) (string, error) {
	var out []string
	for _, c := range fb.Chips {
		s, err := c.sentence(known)
		if err != nil {
			return "", err
		}
		out = append(out, s)
	}
	if text := strings.TrimSpace(fb.Text); text != "" {
		out = append(out, "“"+text+"”")
	}
	if len(out) == 0 {
		return "", errors.New("pick a chip or write something first")
	}
	return strings.Join(out, " "), nil
}

func (c FeedbackChip) sentence(known string) (string, error) {
	switch c {
	case FeedbackTooTechnical:
		return "It was too technical.", nil
	case FeedbackClear:
		return "It was clear.", nil
	case FeedbackTooLong:
		return "It was too long.", nil
	case FeedbackRightLength:
		return "It was the right length.", nil
	case FeedbackTooEasy:
		return "It was too easy.", nil
	case FeedbackTooHard:
		return "It was too hard.", nil
	case FeedbackMoreComparisons:
		if known == "" {
			return "I'd like more comparisons to what I already know.", nil
		}
		return "I'd like more comparisons to " + known + ".", nil
	}
	return "", fmt.Errorf("unknown feedback %q", c)
}
