package embed

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	DefaultOllamaURL   = "http://127.0.0.1:11434"
	DefaultOllamaModel = "nomic-embed-text"
	HashDim            = 256
)

// Embedder turns text into a unit-length dense float32 vector for cosine similarity.
// Swappable slot: local Ollama by default, pure-Go hash fallback when offline, or any custom provider.
type Embedder interface {
	Name() string
	Embed(ctx context.Context, text string) ([]float32, error)
}

// OllamaEmbedder calls a local loopback Ollama server (/api/embed) with no API key or cloud calls.
type OllamaEmbedder struct {
	BaseURL string
	Model   string
	Client  *http.Client
}

func NewOllama(baseURL, model string) *OllamaEmbedder {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultOllamaURL
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultOllamaModel
	}
	return &OllamaEmbedder{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Model:   strings.TrimSpace(model),
		Client: &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (o *OllamaEmbedder) Name() string { return "ollama:" + o.Model }

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	h := u.Host
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		h = parsed
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (o *OllamaEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if !isLoopbackURL(o.BaseURL) {
		return nil, fmt.Errorf("ollama embed URL must be loopback")
	}
	payload, _ := json.Marshal(map[string]any{
		"model": o.Model,
		"input": strings.TrimSpace(text),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+"/api/embed", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ollama embed status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Embeddings [][]float32 `json:"embeddings"`
		Embedding  []float32   `json:"embedding"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	var vec []float32
	if len(parsed.Embeddings) > 0 {
		vec = parsed.Embeddings[0]
	} else if len(parsed.Embedding) > 0 {
		vec = parsed.Embedding
	}
	if len(vec) == 0 {
		return nil, fmt.Errorf("ollama returned empty embedding")
	}
	return Normalize(vec), nil
}

// HashEmbedder is a zero-dependency pure-Go fallback embedder using signed feature hashing
// over lowercased words and character 3-grams.
type HashEmbedder struct{}

func (HashEmbedder) Name() string { return "local-hash-256" }

func (HashEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	vec := make([]float32, HashDim)
	addFeat := func(feat string, weight float32) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(feat))
		sum := h.Sum32()
		idx := int(sum % HashDim)
		if (sum>>8)&1 == 0 {
			vec[idx] += weight
		} else {
			vec[idx] -= weight
		}
	}
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		w := cur.String()
		cur.Reset()
		addFeat("w:"+w, 2.0)
		padded := "^" + w + "$"
		runes := []rune(padded)
		for i := 0; i+3 <= len(runes); i++ {
			addFeat("g:"+string(runes[i:i+3]), 0.6)
		}
	}
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return Normalize(vec), nil
}

// AutoEmbedder tries Primary (e.g. Ollama) and falls back to Fallback (HashEmbedder)
// when Primary is unreachable, retrying Primary after RetryAfter.
type AutoEmbedder struct {
	Primary    Embedder
	Fallback   Embedder
	RetryAfter time.Duration

	mu           sync.Mutex
	failedAt     time.Time
	lastUsedName string
}

func NewAuto(primary, fallback Embedder) *AutoEmbedder {
	if fallback == nil {
		fallback = HashEmbedder{}
	}
	return &AutoEmbedder{
		Primary:    primary,
		Fallback:   fallback,
		RetryAfter: 60 * time.Second,
	}
}

func (a *AutoEmbedder) Name() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastUsedName != "" {
		return a.lastUsedName
	}
	if a.Primary != nil && (a.failedAt.IsZero() || time.Since(a.failedAt) >= a.RetryAfter) {
		return a.Primary.Name()
	}
	return a.Fallback.Name()
}

func (a *AutoEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	a.mu.Lock()
	tryPrimary := a.Primary != nil && (a.failedAt.IsZero() || time.Since(a.failedAt) >= a.RetryAfter)
	a.mu.Unlock()

	if tryPrimary {
		if vec, err := a.Primary.Embed(ctx, text); err == nil {
			a.mu.Lock()
			a.failedAt = time.Time{}
			a.lastUsedName = a.Primary.Name()
			a.mu.Unlock()
			return vec, nil
		}
		a.mu.Lock()
		a.failedAt = time.Now()
		a.lastUsedName = a.Fallback.Name()
		a.mu.Unlock()
	}
	a.mu.Lock()
	a.lastUsedName = a.Fallback.Name()
	a.mu.Unlock()
	return a.Fallback.Embed(ctx, text)
}

func Normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	inv := float32(1.0 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}

func EncodeFloat32s(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func DecodeFloat32s(b []byte) []float32 {
	if len(b)%4 != 0 {
		return nil
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}
