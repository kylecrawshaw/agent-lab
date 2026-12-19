// Package studio turns a text prompt into an image file with OpenRouter's
// Images API and keeps the result where a browser can fetch it.
//
// The model key stays in this server: an agent sandbox only gets the MCP tool
// and a link to the finished image.
package studio

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// AspectRatios the tool accepts. Providers support different sets; these are
// the common ones.
var AspectRatios = []string{"1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3"}

// Studio generates and stores images.
type Studio struct {
	// BaseURL is the OpenRouter API root, e.g. https://openrouter.ai/api/v1.
	BaseURL string
	Model   string
	// Key returns the API key. It is read on every call so that a rotated
	// Secret takes effect without a restart.
	Key func() (string, error)
	// Dir holds the image files; PublicURL is where a person reaches them.
	Dir       string
	PublicURL string
	// Keep is how many images to keep on disk (oldest go first). 0 keeps all.
	Keep int
	HTTP *http.Client
}

// Image describes one generated file.
type Image struct {
	URL         string `json:"url" jsonschema:"link to the image; give this to the person"`
	File        string `json:"file"`
	Model       string `json:"model"`
	AspectRatio string `json:"aspect_ratio"`
}

type apiRequest struct {
	Model       string `json:"model"`
	Prompt      string `json:"prompt"`
	AspectRatio string `json:"aspect_ratio"`
}

type apiResponse struct {
	Data []struct {
		B64JSON   string `json:"b64_json"`
		URL       string `json:"url"`
		MediaType string `json:"media_type"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Generate makes one image and returns where to find it.
func (s *Studio) Generate(ctx context.Context, prompt, aspect string) (*Image, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, errors.New("prompt is empty")
	}
	if aspect == "" {
		aspect = "1:1"
	}
	if !contains(AspectRatios, aspect) {
		return nil, fmt.Errorf("aspect_ratio %q is not one of %s", aspect, strings.Join(AspectRatios, ", "))
	}
	key, err := s.Key()
	if err != nil || key == "" {
		return nil, errors.New("image generation is off: OPENROUTER_API_KEY is not set in .env (then run make secrets)")
	}

	body, _ := json.Marshal(apiRequest{Model: s.Model, Prompt: prompt, AspectRatio: aspect})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.BaseURL, "/")+"/images", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("image request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("read image response: %w", err)
	}
	var out apiResponse
	decodeErr := json.Unmarshal(raw, &out)
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(string(raw))
		if decodeErr == nil && out.Error != nil {
			msg = out.Error.Message
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("image model %s returned HTTP %d: %s%s", s.Model, resp.StatusCode, msg, hint(resp.StatusCode))
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("decode image response: %w", decodeErr)
	}
	if len(out.Data) == 0 {
		return nil, fmt.Errorf("image model %s returned no image", s.Model)
	}

	first := out.Data[0]
	var img []byte
	switch {
	case first.B64JSON != "":
		if img, err = base64.StdEncoding.DecodeString(first.B64JSON); err != nil {
			return nil, fmt.Errorf("decode image data: %w", err)
		}
	case first.URL != "":
		if img, err = s.download(ctx, first.URL); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("image model %s returned an empty image", s.Model)
	}

	name := newName() + extension(first.MediaType, img)
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(s.Dir, name), img, 0o644); err != nil {
		return nil, fmt.Errorf("save image: %w", err)
	}
	s.prune()
	return &Image{
		URL:         strings.TrimRight(s.PublicURL, "/") + "/images/" + name,
		File:        name,
		Model:       s.Model,
		AspectRatio: aspect,
	}, nil
}

var fileRe = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{8}\.(png|jpg|webp)$`)

// ServeImage serves GET /images/{file}. Only names this package wrote are
// answered, so the handler can't be used to read anything else.
func (s *Studio) ServeImage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !fileRe.MatchString(name) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeFile(w, r, filepath.Join(s.Dir, name))
}

func (s *Studio) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return http.DefaultClient
}

func (s *Studio) download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("download image: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("download image: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 48<<20))
}

// prune removes the oldest files beyond Keep. Names start with a timestamp,
// so sorting by name is sorting by age.
func (s *Studio) prune() {
	if s.Keep <= 0 {
		return
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if fileRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > s.Keep {
		_ = os.Remove(filepath.Join(s.Dir, names[0]))
		names = names[1:]
	}
}

func newName() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

func extension(mediaType string, img []byte) string {
	if mediaType == "" {
		mediaType = http.DetectContentType(img)
	}
	switch {
	case strings.Contains(mediaType, "jpeg"):
		return ".jpg"
	case strings.Contains(mediaType, "webp"):
		return ".webp"
	default:
		return ".png"
	}
}

func hint(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return " (check OPENROUTER_API_KEY)"
	case http.StatusPaymentRequired:
		return " (the OpenRouter account is out of credits)"
	case http.StatusNotFound:
		return " (is the model an image model? see https://openrouter.ai/models?output_modalities=image)"
	case http.StatusTooManyRequests:
		return " (rate limited; try again shortly)"
	}
	return ""
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
