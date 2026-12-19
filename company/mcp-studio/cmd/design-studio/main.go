// design-studio gives agents one MCP tool, generate_image, and serves the
// images it makes over plain HTTP.
//
//	POST /mcp              MCP (streamable HTTP), for the RemoteMCPServer
//	GET  /images/{file}    a generated image, for people
//
// It calls OpenRouter's Images API with a key from a mounted Secret, so the
// key never enters an agent sandbox.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kylecrawshaw/agent-lab/company/mcp-studio/internal/studio"
)

type generateIn struct {
	Prompt      string `json:"prompt" jsonschema:"a full description of the image: subject, composition, style, colors (as hex codes) and what to leave out"`
	AspectRatio string `json:"aspect_ratio,omitempty" jsonschema:"one of 1:1, 16:9, 9:16, 4:3, 3:4, 3:2, 2:3 (default 1:1)"`
}

// NewServer registers generate_image on an MCP server.
func NewServer(s *studio.Studio) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "design-studio", Version: "0.1.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "generate_image",
		Description: "Generate one image from a text prompt and return a link to it. " +
			"The prompt is all the image model sees, so put the brand's style, colors and exclusions in it. " +
			"Takes up to a minute.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in generateIn) (*mcp.CallToolResult, *studio.Image, error) {
		img, err := s.Generate(ctx, in.Prompt, in.AspectRatio)
		if err != nil {
			return nil, nil, err
		}
		return nil, img, nil
	})
	return srv
}

func main() {
	listen := flag.String("listen", ":8080", "HTTP listen address")
	dir := flag.String("dir", "/data", "directory for generated images")
	publicURL := flag.String("public-url", "http://localhost:8092", "base URL people use to open images")
	keyFile := flag.String("key-file", "/secrets/OPENROUTER_API_KEY", "file holding the OpenRouter API key")
	model := flag.String("model", "google/gemini-2.5-flash-image", "OpenRouter image model slug")
	baseURL := flag.String("base-url", "https://openrouter.ai/api/v1", "OpenRouter API root")
	keep := flag.Int("keep", 200, "images to keep on disk")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	s := &studio.Studio{
		BaseURL: *baseURL, Model: *model, Dir: *dir, PublicURL: *publicURL, Keep: *keep,
		Key: func() (string, error) {
			raw, err := os.ReadFile(*keyFile)
			return strings.TrimSpace(string(raw)), err
		},
		HTTP: &http.Client{Timeout: 3 * time.Minute},
	}
	server := NewServer(s)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	mux.HandleFunc("GET /images/{file}", s.ServeImage)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })

	log.Info("design-studio listening", "addr", *listen, "model", *model, "publicURL", *publicURL)
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("http server", "error", err)
		os.Exit(1)
	}
}
