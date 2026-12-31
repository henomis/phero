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

package natsmemory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/henomis/phero/v2/internal/natskv"
	"github.com/henomis/phero/v2/internal/snaplog"
	"github.com/henomis/phero/v2/internal/summary"
	"github.com/henomis/phero/v2/llm"
	"github.com/henomis/phero/v2/memory"
	"github.com/henomis/phero/v2/trace"
)

var _ memory.SnapshotStore = (*Memory)(nil)

// valueVersion is the value format with a snapshot: an object holding the
// messages, the absolute position of the first one, and the snapshot. A
// session without a snapshot stays a plain JSON array of messages, which
// older versions read.
const valueVersion = 2

// session is the decoded value of a session's key.
type session struct {
	Version  int              `json:"version"`
	Offset   int              `json:"offset"`
	Messages []llm.Message    `json:"messages"`
	Snapshot *memory.Snapshot `json:"snapshot,omitempty"`
}

// Option configures a Memory instance.
type Option func(*Memory)

// Memory stores llm.Message values in a NATS JetStream Key-Value bucket,
// scoped to a single session.
//
// The provided nats.KeyValue is treated as an injected dependency and is not
// owned by Memory (i.e. Memory does not close the underlying NATS connection).
type Memory struct {
	kv        nats.KeyValue
	sessionID string
	mu        sync.Mutex

	llm              llm.LLM
	summaryThreshold uint
	summarySize      uint

	prune bool
}

// WithPruneCompacted sets whether saving a snapshot drops the messages it
// stands for. It is on by default: the whole session is one KV value, which
// must fit in one NATS message (see SessionTooLargeError), so a long session
// needs its covered messages dropped.
func WithPruneCompacted(prune bool) Option {
	return func(m *Memory) {
		m.prune = prune
	}
}

// New creates a new NATS JetStream KV-backed memory bound to sessionID.
func New(kv nats.KeyValue, sessionID string, options ...Option) (*Memory, error) {
	if kv == nil {
		return nil, ErrNilKeyValue
	}

	if strings.TrimSpace(sessionID) == "" {
		return nil, ErrEmptySessionID
	}

	m := &Memory{
		kv:        kv,
		sessionID: sessionID,
		prune:     true,
	}

	for _, opt := range options {
		if opt != nil {
			opt(m)
		}
	}

	return m, nil
}

// Open binds the JetStream key-value bucket named bucket on nc — creating it if
// it does not exist — and returns a Memory over it, scoped to sessionID.
//
// It exists because [New] takes an already-provisioned bucket, leaving every
// caller to write the same create-then-bind dance: CreateKeyValue reports
// ErrStreamNameAlreadyInUse for a bucket that is already there, which is the
// normal case for every process after the first and a race for two starting at
// once. Treating that as an error means a second replica cannot start.
func Open(nc *nats.Conn, bucket, sessionID string, options ...Option) (*Memory, error) {
	kv, err := natskv.OpenBucket(nc, bucket)
	if err != nil {
		return nil, err
	}

	return New(kv, sessionID, options...)
}

// WithSummarization enables automatic summarization when the number of stored
// messages exceeds summarizeThreshold.
//
// Deprecated: use agent.SetCompaction with this memory instead: it keeps
// snapshots (memory.SnapshotStore), so the agent's summary is stored and the
// log is not rewritten. Summarization here counts messages rather than
// tokens, calls the LLM inside Save, and replaces the oldest messages. It
// keeps working as before, and cannot be combined with snapshots
// (memory.ErrSnapshotsUnsupported).
func WithSummarization(summaryLLM llm.LLM, summarizeThreshold, summarySize uint) Option {
	return func(m *Memory) {
		if summaryLLM != nil {
			// Traced so the summary call counts in the run that saves.
			m.llm = trace.InstrumentLLM(summaryLLM)
		}

		m.summarySize = memory.ClampSummarySize(summarizeThreshold, summarySize)
		m.summaryThreshold = summarizeThreshold
	}
}

func (m *Memory) needSummarization(msgCount int) bool {
	return m.llm != nil && m.summaryThreshold > 0 && msgCount >= int(m.summaryThreshold)
}

// Save retries a write that lost a race this many times in all before giving up
// with ErrConcurrentUpdate.
const saveAttempts = 5

// saveBackoff is the base of the random pause before a retried write. It
// doubles with each attempt, so writers that collided spread out.
const saveBackoff = 10 * time.Millisecond

// load retrieves and JSON-decodes the session from the KV store, with the
// key's revision for a later compare-and-swap write. It returns an empty
// session and revision 0 when the key does not exist yet (or was cleared).
// The caller must hold m.mu.
func (m *Memory) load() (*session, uint64, error) {
	entry, err := m.kv.Get(m.sessionID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return &session{Messages: []llm.Message{}}, 0, nil
		}

		return nil, 0, err
	}

	sess := &session{}

	if bytes.HasPrefix(bytes.TrimSpace(entry.Value()), []byte("{")) {
		if unmarshalErr := json.Unmarshal(entry.Value(), sess); unmarshalErr != nil {
			return nil, 0, unmarshalErr
		}

		if sess.Version != valueVersion {
			return nil, 0, fmt.Errorf("%w: %d", ErrUnknownValueVersion, sess.Version)
		}

		return sess, entry.Revision(), nil
	}

	if unmarshalErr := json.Unmarshal(entry.Value(), &sess.Messages); unmarshalErr != nil {
		return nil, 0, unmarshalErr
	}

	return sess, entry.Revision(), nil
}

// store JSON-encodes the session and writes it back to the KV store, only if
// the key is still at revision: Create when there was no value, Update
// otherwise. A write that lost a race fails with an error matching
// nats.ErrKeyExists; one too large to store, with a *SessionTooLargeError.
// The caller must hold m.mu.
func (m *Memory) store(sess *session, revision uint64) error {
	var (
		data []byte
		err  error
	)

	if sess.Snapshot == nil && sess.Offset == 0 {
		data, err = json.Marshal(sess.Messages)
	} else {
		sess.Version = valueVersion
		data, err = json.Marshal(sess)
	}

	if err != nil {
		return err
	}

	if revision == 0 {
		_, err = m.kv.Create(m.sessionID, data)
	} else {
		_, err = m.kv.Update(m.sessionID, data, revision)
	}

	if tooLarge(err) {
		return &SessionTooLargeError{Session: m.sessionID, Size: len(data), Err: err}
	}

	return err
}

// jsErrMessageTooLarge is the JetStream API error code for a message larger
// than the stream's maximum message size — for a KV bucket, its MaxValueSize.
// nats.go names no error for it.
const jsErrMessageTooLarge nats.ErrorCode = 10054

// tooLarge reports whether a write failed because the value is too big to
// store: over the connection's max_payload, refused by nats.go before sending,
// or over the bucket's MaxValueSize, refused by the server.
func tooLarge(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, nats.ErrMaxPayload) {
		return true
	}

	apiErr, ok := errors.AsType[*nats.APIError](err)

	return ok && apiErr.ErrorCode == jsErrMessageTooLarge
}

// Save appends messages to the session history.
//
// Several processes can save to the same session: the write is a
// compare-and-swap on the key's revision, so the read-modify-write cannot
// overwrite another writer's messages. A write that loses the race reloads the
// history and tries again, up to saveAttempts times, and then fails with
// ErrConcurrentUpdate.
func (m *Memory) Save(ctx context.Context, messages []llm.Message) error {
	if len(messages) == 0 {
		return nil
	}

	// The mutex is not what makes Save safe — the revision check is — but it
	// keeps goroutines of this process from colliding with each other.
	m.mu.Lock()
	defer m.mu.Unlock()

	var (
		summary summaryCache
		lastErr error
	)

	for attempt := range saveAttempts {
		if attempt > 0 {
			if err := sleepBackoff(ctx, attempt); err != nil {
				return err
			}
		}

		sess, revision, err := m.load()
		if err != nil {
			return err
		}

		sess.Messages, err = m.merge(ctx, sess.Messages, messages, &summary)
		if err != nil {
			return err
		}

		err = m.store(sess, revision)
		if err == nil {
			return nil
		}

		if !errors.Is(err, nats.ErrKeyExists) {
			return err
		}

		lastErr = err
	}

	return fmt.Errorf("%w: %w", ErrConcurrentUpdate, lastErr)
}

// merge appends messages to existing and, when the result is over the
// threshold, replaces its oldest messages with a summary.
//
// The summary is an LLM call, so a retried Save does not pay for it again when
// the messages it covers are the same as last time: another writer that won
// the race normally appended at the end, leaving the oldest messages alone.
// It is recomputed only when they differ (another writer summarized first).
func (m *Memory) merge(
	ctx context.Context,
	existing, messages []llm.Message,
	cache *summaryCache,
) ([]llm.Message, error) {
	merged := append(existing, messages...)

	if !m.needSummarization(len(merged)) {
		return merged, nil
	}

	// Split past tool results so none is kept without its tool call.
	split := memory.SplitPoint(merged, int(m.summarySize))
	toSummarize := merged[:split]
	toAppend := merged[split:]

	key, err := json.Marshal(toSummarize)
	if err != nil {
		return nil, err
	}

	if cache.message == nil || !bytes.Equal(cache.key, key) {
		history := memory.FormatSummaryPrompt(toSummarize)

		summaryMsg, llmErr := m.llm.Execute(ctx, []llm.Message{history})
		if llmErr != nil {
			return nil, llmErr
		}

		text, llmErr := summary.Text(summaryMsg)
		if llmErr != nil {
			return nil, llmErr
		}

		msg := llm.SystemMessage(memory.SummarySystemMessagePrefix + text)
		cache.key, cache.message = key, &msg
	}

	result := make([]llm.Message, 0, 1+len(toAppend))
	result = append(result, *cache.message)
	result = append(result, toAppend...)

	return result, nil
}

// summaryCache remembers the last summary Save computed and the messages it
// covers, so a retry can reuse it.
type summaryCache struct {
	key     []byte
	message *llm.Message
}

// sleepBackoff waits a random time up to saveBackoff doubled per attempt, or
// until ctx ends.
func sleepBackoff(ctx context.Context, attempt int) error {
	d := time.Duration(rand.Int64N(int64(saveBackoff << attempt))) //nolint:gosec // jitter, not security

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Retrieve returns all messages currently in memory, ordered from oldest to newest.
//
// query is ignored (matching the behaviour of memory/simple and memory/psql).
//
// With a snapshot, the messages it stands for are replaced by
// memory.SummaryMessages.
func (m *Memory) Retrieve(_ context.Context, _ string) ([]llm.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	sess, _, err := m.load()
	if err != nil {
		return nil, err
	}

	if sess.Snapshot != nil && m.llm == nil {
		return snaplog.View(sess.Messages, sess.Offset, *sess.Snapshot), nil
	}

	return sess.Messages, nil
}

// LoadSnapshot returns the session's latest snapshot (nil when there is none)
// and the messages after it, with their cursors. It returns
// memory.ErrSnapshotsUnsupported with WithSummarization, which rewrites the
// session.
func (m *Memory) LoadSnapshot(_ context.Context) (*memory.Snapshot, []memory.LoggedMessage, error) {
	if m.llm != nil {
		return nil, nil, memory.ErrSnapshotsUnsupported
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	sess, _, err := m.load()
	if err != nil {
		return nil, nil, err
	}

	return sess.Snapshot, snaplog.Tail(sess.Messages, sess.Offset, sess.Snapshot), nil
}

// SaveSnapshot stores s as standing for every message up to and including
// upTo, when the latest snapshot is still prev (memory.ErrSnapshotConflict
// otherwise, even against another process). upTo must be a cursor of this
// session after prev's (memory.ErrInvalidCursor otherwise). The write is a
// compare-and-swap on the key's revision, retried as Save's is, so messages
// another process appends meanwhile are kept. Covered messages are dropped
// unless WithPruneCompacted(false).
func (m *Memory) SaveSnapshot(ctx context.Context, s memory.Snapshot, upTo memory.Cursor, prev *memory.Snapshot) error {
	if m.llm != nil {
		return memory.ErrSnapshotsUnsupported
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var lastErr error

	for attempt := range saveAttempts {
		if attempt > 0 {
			if err := sleepBackoff(ctx, attempt); err != nil {
				return err
			}
		}

		sess, revision, err := m.load()
		if err != nil {
			return err
		}

		pos, err := snaplog.Cutoff(sess.Snapshot, prev, upTo, sess.Offset+len(sess.Messages))
		if err != nil {
			return err
		}

		snap := s
		snap.UpTo = upTo
		sess.Snapshot = &snap

		if m.prune && pos >= sess.Offset {
			sess.Messages = sess.Messages[pos+1-sess.Offset:]
			sess.Offset = pos + 1
		}

		err = m.store(sess, revision)
		if err == nil {
			return nil
		}

		if !errors.Is(err, nats.ErrKeyExists) {
			return err
		}

		lastErr = err
	}

	return fmt.Errorf("%w: %w", ErrConcurrentUpdate, lastErr)
}

// Clear removes all messages for this session.
func (m *Memory) Clear(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.kv.Purge(m.sessionID); err != nil && !errors.Is(err, nats.ErrKeyNotFound) {
		return err
	}

	return nil
}
