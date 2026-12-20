package slackbot

import (
	"context"
	"strings"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"
)

func TestLongAnswerIsAttachedAsAFile(t *testing.T) {
	h, fs, _ := setup(t)
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "LONGREPORT please", TS: "1.1"})
	if len(fs.uploads) != 1 || !strings.HasSuffix(fs.uploads[0].as, "-answer.md") || len(fs.uploads[0].text) < uploadAt {
		t.Fatalf("uploads = %d", len(fs.uploads))
	}
	for _, r := range fs.replies {
		if len([]rune(r.text)) > splitAt {
			t.Errorf("a message of %d characters was posted", len(r.text))
		}
	}
	if !strings.Contains(fs.replies[len(fs.replies)-1].text, "attached as a file") {
		t.Errorf("the reply should point at the file")
	}
	if fs.turns["D1/1.1"].ContextID == "" {
		t.Errorf("the answer should still carry its Turn tag")
	}
}

func TestSplitMessageKeepsCodeBlocksClosed(t *testing.T) {
	text := "intro\n\n```\n" + strings.Repeat("line of code\n", 400) + "```\n\noutro"
	parts := splitMessage(text, 1000)
	if len(parts) < 4 {
		t.Fatalf("parts = %d", len(parts))
	}
	for i, p := range parts {
		if len([]rune(p)) > 1000 {
			t.Errorf("part %d is %d long", i, len(p))
		}
		if strings.Count(p, "```")%2 != 0 {
			t.Errorf("part %d leaves a code block open:\n%s", i, p)
		}
	}
	if joined := strings.Join(parts, "\n"); !strings.Contains(joined, "intro") || !strings.Contains(joined, "outro") {
		t.Errorf("text lost")
	}
}

func TestAgentFilesAreUploadedOrLinked(t *testing.T) {
	h, fs, _ := setup(t)
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "FILESPLEASE for the blog", TS: "2.1"})
	if len(fs.uploads) != 1 || fs.uploads[0].as != "header.png" || fs.uploads[0].text != "PNG" {
		t.Errorf("uploads = %+v", fs.uploads)
	}
	if last := fs.replies[len(fs.replies)-1].text; !strings.Contains(last, "<https://example.com/report.pdf|") {
		t.Errorf("link missing: %q", last)
	}
}

func TestSharedFilesReachTheAgent(t *testing.T) {
	h, fs, fk := setup(t)
	h.Handle(context.Background(), Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "summarise this", TS: "3.1", Files: []InFile{
		{Name: "q3.csv", MediaType: "text/csv", URL: "https://files.slack.com/q3.csv", Size: 10},
		{Name: "tool.exe", MediaType: "application/octet-stream", URL: "https://files.slack.com/tool.exe", Size: 10},
	}})
	parts := fk.calls[0].Message.Parts
	if len(parts) != 2 {
		t.Fatalf("parts = %d", len(parts))
	}
	raw, ok := parts[1].Content.(a2atypes.Raw)
	if !ok || parts[1].Filename != "q3.csv" || parts[1].MediaType != "text/csv" || string(raw) != "contents of https://files.slack.com/q3.csv" {
		t.Errorf("file part = %#v", parts[1])
	}
	if len(fs.ephemerals) != 1 || !strings.Contains(fs.ephemerals[0].text, "tool.exe (type not supported)") {
		t.Errorf("ephemerals = %+v", fs.ephemerals)
	}
}

func TestResetStartsANewSession(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> finance: hotel limit?", TS: "4.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "new", TS: "4.2", ThreadTS: "4.1"})
	if !strings.Contains(fs.replies[len(fs.replies)-1].text, "Starting fresh with `finance-ops`") {
		t.Fatalf("reply = %q", fs.replies[len(fs.replies)-1].text)
	}
	h.threads = nil // and it holds across a restart
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "what about meals?", TS: "4.3", ThreadTS: "4.1"})
	last := fk.calls[len(fk.calls)-1]
	if last.Message.ContextID != "" || fk.paths[len(fk.paths)-1] != "/agents/kagent/finance-ops" {
		t.Errorf("want a new finance-ops session, got %q at %s", last.Message.ContextID, fk.paths[len(fk.paths)-1])
	}
}

func TestPickAnAgentStartsAThread(t *testing.T) {
	h, fs, fk := setup(t)
	menu := h.AgentMenu()[0].(*slack.SectionBlock).Accessory.SelectElement
	if menu == nil || len(menu.Options) < 3 || menu.Options[0].Value != "kagent/concierge" {
		t.Fatalf("menu = %#v", menu)
	}
	h.StartWith(context.Background(), "CGEN", "U1", "kagent/finance-ops")
	h.StartWith(context.Background(), "CGEN", "U1", "kagent/not-routed") // ignored
	if len(fs.replies) != 1 || !strings.Contains(fs.replies[0].text, "talking to `finance-ops`") {
		t.Fatalf("replies = %+v", fs.replies)
	}
	h.Handle(context.Background(), Inbound{Channel: "CGEN", User: "U1", Text: "hotel limit?", TS: "77.8", ThreadTS: "77.7"})
	if len(fk.calls) != 1 || fk.paths[0] != "/agents/kagent/finance-ops" {
		t.Errorf("thread reply should go to finance-ops: %v", fk.paths)
	}
}

func TestUnownedRunPausesInTheFallbackChannel(t *testing.T) {
	h, fs, fk := setup(t)
	h.Config.FallbackChannel, h.Config.FallbackOwner = "COPS", "UOWNER"
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = approvalPayload()
	// The trigger bridge started the run; kagent holds it paused.
	_, _ = fk.SendMessage(context.Background(), &a2atypes.SendMessageRequest{Message: a2atypes.NewMessage(a2atypes.MessageRoleUser, a2atypes.NewTextPart("scale it"))})
	h.Follow = Follower(h.Task)
	if err := h.WatchUnowned(context.Background(), "kagent/k8s-triage", "t"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the approval", func() bool { r, _ := fs.counts(); return r == 1 })
	if fs.replies[0].channel != "COPS" || !strings.Contains(fs.replies[0].text, "<@UOWNER>") {
		t.Errorf("approval = %+v", fs.replies[0])
	}
}
