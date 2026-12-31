// Copyright 2026 Simone Vellei
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"iter"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/henomis/phero/v2/embedding"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/trace"
	"github.com/henomis/phero/v2/vectorstore"
)

const (
	// defaultSimilarityThreshold is the minimum cosine similarity for a cache hit.
	defaultSimilarityThreshold = 0.95
	// cachePayloadKey is the vectorstore payload key holding the serialized result.
	cachePayloadKey = "result"
	// cacheContractKey is the vectorstore payload key holding the call contract
	// fingerprint (see callContract).
	cacheContractKey = "contract"
)

// SemanticCacheOption configures a SemanticCache middleware.
type SemanticCacheOption func(*semanticCacheConfig)

type semanticCacheConfig struct {
	threshold     float32
	reportUsage   bool
	skipWithTools bool
}

// WithSimilarityThreshold sets the minimum cosine similarity (0..1) a stored
// entry must reach to be served from the cache. Higher is stricter.
// Default: 0.95.
func WithSimilarityThreshold(threshold float32) SemanticCacheOption {
	return func(c *semanticCacheConfig) { c.threshold = threshold }
}

// WithReportCachedUsage controls the Usage reported on a cache hit. By default
// a hit reports zero tokens (no model call was made), which keeps cost
// accounting truthful. Enable this to instead return the usage recorded when
// the entry was first stored.
func WithReportCachedUsage(report bool) SemanticCacheOption {
	return func(c *semanticCacheConfig) { c.reportUsage = report }
}

// WithSkipToolCalls controls whether requests that include tools bypass the
// cache entirely. Replaying a cached assistant turn that carries tool calls
// makes the agent re-execute those tools, which may not be safe. By default
// such requests are not cached. Disable this to cache them anyway.
func WithSkipToolCalls(skip bool) SemanticCacheOption {
	return func(c *semanticCacheConfig) { c.skipWithTools = skip }
}

// NewSemanticCache returns an llm.Middleware that caches LLM responses keyed
// by the semantic similarity of the conversation.
//
// On each Execute the conversation is embedded with embedder and the nearest
// neighbour is looked up in store; if its cosine similarity meets the
// configured threshold, the stored response is returned without calling the
// underlying LLM. Otherwise the inner LLM is called and its response is
// embedded and persisted for future hits.
//
//	cacheMW, err := middleware.NewSemanticCache(embedder, store)
//	if err != nil { ... }
//	client := llm.Use(base, cacheMW)
func NewSemanticCache(
	embedder embedding.Embedder, store vectorstore.Store, opts ...SemanticCacheOption,
) (llm.Middleware, error) {
	if embedder == nil {
		return nil, ErrNilEmbedder
	}

	if store == nil {
		return nil, ErrNilStore
	}

	cfg := &semanticCacheConfig{
		threshold:     defaultSimilarityThreshold,
		reportUsage:   false,
		skipWithTools: true,
	}
	for _, o := range opts {
		o(cfg)
	}

	if cfg.threshold < 0 || cfg.threshold > 1 {
		return nil, ErrInvalidThreshold
	}

	return func(next llm.LLM) llm.LLM {
		return &semanticCacheLLM{
			inner:    next,
			embedder: embedder,
			store:    store,
			cfg:      cfg,
		}
	}, nil
}

// semanticCacheLLM is the concrete LLM produced by the SemanticCache middleware.
type semanticCacheLLM struct {
	inner    llm.LLM
	embedder embedding.Embedder
	store    vectorstore.Store
	cfg      *semanticCacheConfig

	ensure sync.Once
}

// Execute serves a cached response when a sufficiently similar conversation has
// been seen, otherwise delegates to the inner LLM and stores the response.
//
// Cache failures (embedding, store) never block a call: they degrade to a
// normal, uncached Execute.
func (s *semanticCacheLLM) Execute(
	ctx context.Context, messages []llm.Message, opts ...llm.CallOption,
) (*llm.Result, error) {
	entry, cached := s.check(ctx, messages, opts)
	if cached != nil {
		return cached, nil
	}

	result, err := s.inner.Execute(ctx, messages, opts...)
	if err != nil {
		return nil, err
	}

	if entry != nil {
		s.persist(ctx, entry.vector, entry.contract, result)
	}

	return result, nil
}

// ExecuteStream serves a cached response as a single terminal chunk, as
// Execute does. On a miss it streams from inner and stores the assembled
// result once the stream completes.
func (s *semanticCacheLLM) ExecuteStream(
	ctx context.Context, messages []llm.Message, opts ...llm.CallOption,
) iter.Seq2[llm.StreamChunk, error] {
	return func(yield func(llm.StreamChunk, error) bool) {
		entry, cached := s.check(ctx, messages, opts)
		if cached != nil {
			yield(chunkFromResult(cached), nil)
			return
		}

		for chunk, err := range llm.StreamOrBuffer(ctx, s.inner, messages, opts...) {
			if err == nil && chunk.Done && entry != nil {
				s.persist(ctx, entry.vector, entry.contract, resultFromChunk(chunk))
			}

			if !yield(chunk, err) || err != nil {
				return
			}
		}
	}
}

// cacheEntry identifies where a call's response is stored in the cache.
type cacheEntry struct {
	vector   vectorstore.Vector
	contract string
}

// check looks the call up in the cache. It returns the cached result on a
// hit; on a miss, the entry to store the response under, or nil when the call
// is not cached (it offers tools and those skip the cache, or the cache
// failed: cache failures never block a call).
func (s *semanticCacheLLM) check(
	ctx context.Context, messages []llm.Message, opts []llm.CallOption,
) (*cacheEntry, *llm.Result) {
	cfg := llm.NewCallConfig(opts...)

	if s.cfg.skipWithTools && len(cfg.Tools) > 0 {
		return nil, nil
	}

	if err := s.ensureCollection(ctx); err != nil {
		return nil, nil
	}

	contract := callContract(cfg)
	key := cacheKey(messages, cfg.Tools)

	vectors, err := s.embedder.Embed(ctx, []string{key})
	if err != nil || len(vectors) == 0 {
		return nil, nil
	}

	vector := vectors[0]

	if cached := s.lookup(ctx, vector, contract); cached != nil {
		trace.SpanFrom(ctx).AddEvent(eventCacheHit)

		if call, ok := trace.PayloadFrom[*trace.LLMCall](ctx); ok {
			call.CacheHit = true
		}

		return nil, cached
	}

	trace.SpanFrom(ctx).AddEvent(eventCacheMiss)

	return &cacheEntry{vector: vector, contract: contract}, nil
}

// ensureCollection ensures the backing collection exists, at most once.
func (s *semanticCacheLLM) ensureCollection(ctx context.Context) error {
	var ensureErr error

	s.ensure.Do(func() { ensureErr = s.store.EnsureCollection(ctx) })

	return ensureErr
}

// lookup returns a cached result when the nearest neighbour meets the
// configured similarity threshold and was stored under the same call contract,
// or nil on a miss or any failure.
func (s *semanticCacheLLM) lookup(ctx context.Context, vector vectorstore.Vector, contract string) *llm.Result {
	// Filter in the store, not after it: the nearest point overall may belong to
	// another contract while a matching entry sits just behind it.
	filter := vectorstore.NewFilter(vectorstore.Eq(cacheContractKey, contract))

	scored, err := s.store.Query(ctx, vector, 1, vectorstore.WithFilter(filter))
	if err != nil || len(scored) == 0 {
		return nil
	}

	best := scored[0]
	if best.Score < s.cfg.threshold {
		return nil
	}

	// Similarity is about the conversation; the contract is exact. An answer
	// stored as free text must never be served to a call that demands a schema,
	// however close the conversations are. Re-checked here in case a store
	// applies filters loosely.
	if stored, _ := best.Payload[cacheContractKey].(string); stored != contract {
		return nil
	}

	raw, ok := best.Payload[cachePayloadKey].(string)
	if !ok {
		return nil
	}

	var result llm.Result
	if jsonErr := json.Unmarshal([]byte(raw), &result); jsonErr != nil {
		return nil
	}

	if !s.cfg.reportUsage {
		result.Usage = &llm.Usage{}
	}

	return &result
}

// persist stores a result against its conversation embedding for future hits.
// Failures are silently ignored so caching never breaks a successful call. An
// empty or refused answer is not stored: the next call may get a real one.
func (s *semanticCacheLLM) persist(
	ctx context.Context, vector vectorstore.Vector, contract string, result *llm.Result,
) {
	if result == nil || result.Message == nil || result.FinishReason == llm.FinishContentFilter ||
		(len(result.Message.ToolCalls) == 0 && strings.TrimSpace(result.Message.TextContent()) == "") {
		return
	}

	raw, err := json.Marshal(result)
	if err != nil {
		return
	}

	_ = s.store.Upsert(ctx, []vectorstore.Point{{
		ID:      uuid.NewString(),
		Vector:  vector,
		Payload: map[string]any{cachePayloadKey: string(raw), cacheContractKey: contract},
	}})
}

// callContract fingerprints the parts of a call that constrain the shape of the
// answer — the response format and the tool choice — so that a cached answer is
// only served to a call that asked for the same shape. It is empty for an
// unconstrained call. Entries stored before contracts existed carry none, so
// they no longer match anything and the cache re-warms.
func callContract(cfg *llm.CallConfig) string {
	if cfg.ResponseFormat == nil && cfg.ToolChoice == nil && cfg.MaxOutputTokens == 0 {
		return ""
	}

	// toolChoice mirrors llm.ToolChoice without its JSON tags, so that the
	// fingerprint, and so the stored entries, stay the same if those tags change.
	type toolChoice struct {
		Mode llm.ToolChoiceMode
		Name string
	}

	type contract struct {
		Format     string         `json:"format,omitempty"`
		Schema     map[string]any `json:"schema,omitempty"`
		ToolChoice *toolChoice    `json:"tool_choice,omitempty"`
		// MaxOutputTokens keeps an answer cut at a limit from being served to
		// a call with another limit.
		MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	}

	c := contract{MaxOutputTokens: cfg.MaxOutputTokens}
	if tc := cfg.ToolChoice; tc != nil {
		c.ToolChoice = &toolChoice{Mode: tc.Mode, Name: tc.Name}
	}

	if f := cfg.ResponseFormat; f != nil {
		c.Format = f.Name()
		c.Schema = f.Schema()
	}

	// encoding/json sorts map keys, so equal schemas encode identically.
	raw, err := json.Marshal(c)
	if err != nil {
		// An unencodable contract cannot be compared; a fresh UUID never matches,
		// so the call is answered by the model rather than from a wrong entry.
		return uuid.NewString()
	}

	sum := sha256.Sum256(raw)

	return hex.EncodeToString(sum[:])
}

// cacheKey builds a stable textual representation of the request used as the
// embedding input. It includes every message's role and text plus the sorted
// tool names so semantically equivalent conversations map to nearby vectors.
func cacheKey(messages []llm.Message, tools []*llm.Tool) string {
	var sb strings.Builder
	for _, m := range messages {
		sb.WriteString(m.Role)
		sb.WriteByte(':')
		sb.WriteString(m.TextContent())
		sb.WriteByte('\n')
	}

	if len(tools) > 0 {
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			if t != nil {
				names = append(names, t.Name())
			}
		}

		sort.Strings(names)
		sb.WriteString("tools:")
		sb.WriteString(strings.Join(names, ","))
	}

	return sb.String()
}
