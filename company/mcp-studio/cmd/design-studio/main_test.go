package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/company/mcp-studio/internal/studio"
)

// A 1x1 PNG.
const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// fakeOpenRouter answers POST /images the way OpenRouter does.
func fakeOpenRouter(t *testing.T, status int, got *map[string]any, auth *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		*auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = io.WriteString(w, `{"error":{"code":402,"message":"Insufficient credits"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"`+pixel+`","media_type":"image/png"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func connect(t *testing.T, s *studio.Studio) (*mcp.ClientSession, *httptest.Server) {
	t.Helper()
	server := NewServer(s)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	mux.HandleFunc("GET /images/{file}", s.ServeImage)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.PublicURL = srv.URL
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs, srv
}

// TestGenerateAndFetch runs the whole path: an MCP call with the SDK's
// streamable HTTP client (the transport kagent uses), the request to the
// image API, and a browser-style GET of the returned link.
func TestGenerateAndFetch(t *testing.T) {
	var got map[string]any
	var auth string
	api := fakeOpenRouter(t, http.StatusOK, &got, &auth)
	s := &studio.Studio{BaseURL: api.URL, Model: "test/image-model", Dir: t.TempDir(), Keep: 2,
		Key: func() (string, error) { return "sk-test", nil }}
	cs, _ := connect(t, s)
	ctx := context.Background()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "generate_image",
		Arguments: map[string]any{"prompt": "a blue arrow arriving at a door", "aspect_ratio": "16:9"}})
	if err != nil || res.IsError {
		t.Fatalf("generate_image: %v %+v", err, res)
	}
	if auth != "Bearer sk-test" || got["model"] != "test/image-model" || got["aspect_ratio"] != "16:9" ||
		got["prompt"] != "a blue arrow arriving at a door" {
		t.Errorf("request to the image API: auth=%q body=%v", auth, got)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var img studio.Image
	if err := json.Unmarshal(raw, &img); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(img.URL, "/images/"+img.File) || !strings.HasSuffix(img.File, ".png") {
		t.Fatalf("image = %+v", img)
	}

	resp, err := http.Get(img.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want, _ := base64.StdEncoding.DecodeString(pixel)
	if resp.StatusCode != http.StatusOK || string(body) != string(want) || resp.Header.Get("Content-Type") != "image/png" {
		t.Errorf("GET %s: status %d, %d bytes, type %q", img.URL, resp.StatusCode, len(body), resp.Header.Get("Content-Type"))
	}

	// Only Keep images stay on disk.
	for i := 0; i < 3; i++ {
		if _, err := s.Generate(ctx, "another", ""); err != nil {
			t.Fatal(err)
		}
	}
	if files, _ := os.ReadDir(s.Dir); len(files) != 2 {
		t.Errorf("%d files on disk, want 2", len(files))
	}
}

func TestErrorsReachTheAgent(t *testing.T) {
	var got map[string]any
	var auth string
	api := fakeOpenRouter(t, http.StatusPaymentRequired, &got, &auth)
	key := "sk-test"
	s := &studio.Studio{BaseURL: api.URL, Model: "test/image-model", Dir: t.TempDir(),
		Key: func() (string, error) { return key, nil }}
	cs, srv := connect(t, s)
	ctx := context.Background()

	call := func(args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "generate_image", Arguments: args})
		if err != nil {
			return err.Error()
		}
		if !res.IsError {
			t.Fatalf("expected an error for %v", args)
		}
		raw, _ := json.Marshal(res.Content)
		return string(raw)
	}
	if msg := call(map[string]any{"prompt": "x"}); !strings.Contains(msg, "HTTP 402") || !strings.Contains(msg, "out of credits") {
		t.Errorf("402 message = %s", msg)
	}
	if msg := call(map[string]any{"prompt": "x", "aspect_ratio": "7:1"}); !strings.Contains(msg, "aspect_ratio") {
		t.Errorf("bad ratio message = %s", msg)
	}
	key = ""
	if msg := call(map[string]any{"prompt": "x"}); !strings.Contains(msg, "OPENROUTER_API_KEY is not set") {
		t.Errorf("missing key message = %s", msg)
	}

	// The image route serves nothing but files the studio named.
	for _, p := range []string{"/images/..%2f..%2fetc%2fpasswd", "/images/notes.txt", "/images/"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, resp.StatusCode)
		}
	}
}
