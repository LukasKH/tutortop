package threads

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LukasKH/tutortop/internal/workspace"
)

// The learner's pictures reach the agent with the message, and the chat
// lists them, so they show again after a restart. A message with too many
// isn't sent at all.
func TestSendMessageWithImages(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	chat := NewChatService(&workspace.Store{Root: filepath.Dir(w.Dir)}, ag)
	png := []byte("\x89PNG\r\n\x1a\nthe error")
	plan := workspace.PlanThread.String()

	// Only a picture, no words.
	if err := chat.SendMessage(w.ID, plan, " ", [][]byte{png}); err != nil {
		t.Fatal(err)
	}
	turn := fake.next(t)
	if len(turn.images) != 1 || turn.images[0].MIMEType != "image/png" {
		t.Fatalf("the agent got images %+v, want the PNG", turn.images)
	}
	if b, _ := os.ReadFile(turn.images[0].Path); string(b) != string(png) {
		t.Errorf("the agent's image file holds %q, want the PNG", b)
	}
	turn.end(nil)
	items, _ := chat.Chat(w.ID, plan)
	if len(items) != 1 || len(items[0].Images) != 1 {
		t.Fatalf("chat %+v, want the message with its image", items)
	}
	url, err := chat.ChatImage(w.ID, plan, items[0].Images[0])
	if want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png); err != nil || url != want {
		t.Errorf("ChatImage = %q, %v; want %q", url, err, want)
	}

	tooMany := make([][]byte, workspace.MaxChatImages+1)
	for i := range tooMany {
		tooMany[i] = png
	}
	if err := chat.SendMessage(w.ID, plan, "look", tooMany); err == nil {
		t.Error("sent a message with too many images")
	}
	if err := chat.SendMessage(w.ID, plan, "look", [][]byte{[]byte("%PDF-1.7")}); err == nil {
		t.Error("sent a message with a PDF")
	}
	if items, _ := chat.Chat(w.ID, plan); len(items) != 1 {
		t.Errorf("chat %+v, want nothing posted for the refused messages", items)
	}
}

// A hint the attempt log can't record isn't asked for: it would count against
// mastery without showing in progress.
func TestUnrecordedHintIsNotSent(t *testing.T) {
	ag, _, w := newHeldAgents(t)
	chat := NewChatService(&workspace.Store{Root: filepath.Dir(w.Dir)}, ag)
	if err := os.MkdirAll(filepath.Join(w.Dir, ".tutortop", "attempts.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := chat.RequestHint(w.ID, "0001-a", 1); err == nil {
		t.Fatal("RequestHint succeeded without recording the hint")
	}
	if items, _ := chat.Chat(w.ID, workspace.TaskThread("0001-a").String()); len(items) != 0 {
		t.Fatalf("chat %+v, want no hint request", items)
	}
}

// What the learner adds in the setup form's open box reaches the tutor after
// their answers, trimmed. A box left blank adds nothing.
func TestAnswerQuestionsWithExtra(t *testing.T) {
	ag, fake, w := newHeldAgents(t)
	chat := NewChatService(&workspace.Store{Root: filepath.Dir(w.Dir)}, ag)
	plan := workspace.PlanThread.String()
	ask := func() {
		t.Helper()
		q := workspace.Questions{Thread: plan, Questions: []workspace.Question{
			{ID: "why", Question: "Why Go?"},
			{ID: "know", Question: "What do you know?"},
		}}
		if err := w.SetQuestions(&q); err != nil {
			t.Fatal(err)
		}
	}
	answers := map[string]string{"why": "servers", "know": "Python"}

	ask()
	if err := chat.AnswerQuestions(w.ID, answers, "  Use https://go.dev/tour/ please\n"); err != nil {
		t.Fatal(err)
	}
	turn := fake.next(t)
	want := "→ Python\n\nAnything else:\nUse https://go.dev/tour/ please\n"
	if !strings.HasSuffix(turn.text, want) {
		t.Errorf("the tutor got %q, want it to end with %q", turn.text, want)
	}
	turn.end(nil)
	if items, _ := chat.Chat(w.ID, plan); len(items) != 1 || !strings.HasSuffix(items[0].Text, want) {
		t.Errorf("chat %+v, want the answers with the extra text", items)
	}

	ask()
	if err := chat.AnswerQuestions(w.ID, answers, " \n "); err != nil {
		t.Fatal(err)
	}
	if turn := fake.next(t); strings.Contains(turn.text, "Anything else") {
		t.Errorf("the tutor got %q, want no extra section for a blank box", turn.text)
	}
}
