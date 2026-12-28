package api

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/crewbell/crewbell/internal/embed"
	"github.com/crewbell/crewbell/internal/store"
)

// SetEmbedder swaps the active Embedder implementation (e.g. for tests or custom providers).
func (s *Server) SetEmbedder(e embed.Embedder) {
	s.embedMu.Lock()
	s.embedder = e
	s.embedMu.Unlock()
}

func (s *Server) getEmbedder() embed.Embedder {
	s.embedMu.Lock()
	defer s.embedMu.Unlock()
	if s.embedder != nil {
		return s.embedder
	}
	baseURL := ""
	model := ""
	if s.store != nil {
		baseURL = s.store.GetConfig("embed_url", "")
		model = s.store.GetConfig("embed_model", "")
	}
	s.embedder = embed.NewAuto(embed.NewOllama(baseURL, model), embed.HashEmbedder{})
	return s.embedder
}

func inboxEmbedText(it store.InboxItem) string {
	var parts []string
	if t := strings.TrimSpace(it.Title); t != "" {
		parts = append(parts, t)
	}
	if b := strings.TrimSpace(it.Body); b != "" && b != strings.TrimSpace(it.Title) {
		if len(b) > 1200 {
			b = b[:1200]
		}
		parts = append(parts, b)
	}
	if r := strings.TrimSpace(it.Resolution); r != "" {
		parts = append(parts, "Decision: "+r)
	}
	return strings.Join(parts, "\n")
}

// EnsureInboxEmbeddings computes and caches embeddings for up to maxBatch unembedded inbox items.
func (s *Server) EnsureInboxEmbeddings(ctx context.Context, maxBatch int) (string, int) {
	if s.store == nil {
		return "", 0
	}
	emb := s.getEmbedder()
	// Probe once to resolve AutoEmbedder's active model name.
	if _, err := emb.Embed(ctx, "probe"); err != nil {
		return emb.Name(), 0
	}
	model := emb.Name()
	items, err := s.store.ListUnembeddedInboxItems(model, maxBatch)
	if err != nil || len(items) == 0 {
		return model, 0
	}
	done := 0
	for _, it := range items {
		if ctx.Err() != nil {
			break
		}
		text := inboxEmbedText(it)
		if text == "" {
			continue
		}
		vec, err := emb.Embed(ctx, text)
		if err != nil {
			continue
		}
		if err := s.store.UpsertInboxEmbedding(ctx, it.ID, emb.Name(), vec); err == nil {
			done++
		}
	}
	return emb.Name(), done
}

// hybridSearchInbox combines SQLite FTS5 keyword matching with cosine similarity over
// cached local embeddings: hybridScore = 0.55*ftsNorm + 0.45*max(0, cosSim).
func (s *Server) hybridSearchInbox(ctx context.Context, f store.InboxSearchFilter) ([]store.InboxSearchHit, string, error) {
	q := strings.TrimSpace(f.Query)
	if q == "" {
		hits, err := s.store.SearchInbox(f)
		return hits, "", err
	}

	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}

	// 1. Keyword FTS5 hits.
	ftsHits, err := s.store.SearchInbox(f)
	if err != nil {
		return nil, "", err
	}
	ftsByID := make(map[string]store.InboxSearchHit, len(ftsHits))
	ftsNorm := make(map[string]float64, len(ftsHits))
	for i, h := range ftsHits {
		ftsByID[h.Item.ID] = h
		// Rank-order + BM25 normalized score in (0.3, 1.0].
		ftsNorm[h.Item.ID] = 0.3 + 0.7/(1.0+float64(i)*0.25+math.Abs(h.Rank)*0.05)
	}

	// 2. Semantic cosine similarity over filtered candidates.
	emb := s.getEmbedder()
	qVec, err := emb.Embed(ctx, q)
	if err != nil || len(qVec) == 0 {
		return ftsHits, "", nil
	}
	model := emb.Name()

	// Embed a small batch lazily if any items are still missing vectors.
	if unembedded, uErr := s.store.ListUnembeddedInboxItems(model, 48); uErr == nil && len(unembedded) > 0 {
		for _, it := range unembedded {
			if ctx.Err() != nil {
				break
			}
			if txt := inboxEmbedText(it); txt != "" {
				if v, vErr := emb.Embed(ctx, txt); vErr == nil {
					_ = s.store.UpsertInboxEmbedding(ctx, it.ID, emb.Name(), v)
				}
			}
		}
	}

	vecs, err := s.store.ListInboxEmbeddings(model)
	if err != nil || len(vecs) == 0 {
		return ftsHits, model, nil
	}

	candFilter := f
	candFilter.Query = ""
	candFilter.Limit = 200
	candidates, err := s.store.SearchInbox(candFilter)
	if err != nil {
		return ftsHits, model, nil
	}

	minCos := 0.25
	if model == (embed.HashEmbedder{}).Name() {
		minCos = 0.18
	}

	type scored struct {
		hit   store.InboxSearchHit
		score float64
	}
	merged := make([]scored, 0, len(ftsHits)+16)
	seen := make(map[string]bool, len(ftsHits)+16)

	for _, cand := range candidates {
		id := cand.Item.ID
		fScore, hasFTS := ftsNorm[id]
		cos := 0.0
		if v, ok := vecs[id]; ok {
			cos = embed.CosineSimilarity(qVec, v)
		}
		if !hasFTS && cos < minCos {
			continue
		}
		h := cand
		if fh, ok := ftsByID[id]; ok {
			h = fh
		}
		posCos := math.Max(0, cos)
		hybrid := 0.55*fScore + 0.45*posCos
		h.Rank = hybrid
		merged = append(merged, scored{hit: h, score: hybrid})
		seen[id] = true
	}
	for id, fh := range ftsByID {
		if seen[id] {
			continue
		}
		hybrid := 0.55 * ftsNorm[id]
		fh.Rank = hybrid
		merged = append(merged, scored{hit: fh, score: hybrid})
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		return merged[i].hit.Item.CreatedAt > merged[j].hit.Item.CreatedAt
	})
	if len(merged) > limit {
		merged = merged[:limit]
	}
	out := make([]store.InboxSearchHit, len(merged))
	for i, m := range merged {
		out[i] = m.hit
	}
	return out, model, nil
}
