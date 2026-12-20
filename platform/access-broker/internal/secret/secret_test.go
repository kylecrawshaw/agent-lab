package secret

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const marker = "tok-3f9a1c-MARKER"

type holder struct {
	Name  string
	Token Secret
	Ptr   *Secret
}

func TestNeverPrinted(t *testing.T) {
	s := New(marker)
	h := holder{Name: "x", Token: s, Ptr: &s}

	var out []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		out = append(out, fmt.Sprintf(verb, s), fmt.Sprintf(verb, h), fmt.Sprintf(verb, &h))
	}
	out = append(out, fmt.Sprint(s), fmt.Sprintln(h), s.String(), s.GoString())

	j, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, string(j))
	jm, err := json.Marshal(map[Secret]Secret{s: s})
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, string(jm))

	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	log.Debug("attr", "token", s)
	log.Debug("ptr", "token", &s)
	log.Debug("struct", "holder", h)
	log.Debug("any", slog.Any("holder", &h))
	log.Info("group", slog.Group("g", "token", s))
	var text bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("text", "token", s, "holder", h)
	out = append(out, buf.String(), text.String())

	for _, o := range out {
		if strings.Contains(o, marker) {
			t.Fatalf("marker leaked: %s", o)
		}
	}
	if !strings.Contains(buf.String(), redacted) {
		t.Fatalf("expected %q in log output: %s", redacted, buf.String())
	}
}

func TestReveal(t *testing.T) {
	s := New(marker)
	if s.Reveal() != marker {
		t.Fatal("Reveal must return the value")
	}
	if s.IsZero() || !New("").IsZero() {
		t.Fatal("IsZero")
	}
	if !s.Equal(New(marker)) || s.Equal(New("other")) {
		t.Fatal("Equal")
	}
}
