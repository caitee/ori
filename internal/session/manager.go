package session

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ori/internal/jsonutil"

	"github.com/gofrs/flock"
)

// SessionStore defines session persistence interface.
//
// Save rewrites the entire session file. It's the right tool for migrations,
// compaction, or explicit flushes — but on hot paths prefer AppendMessage,
// which appends a single JSONL line.
type SessionStore interface {
	// LockTurn reserves the transcript across processes until the caller releases it.
	LockTurn(ctx context.Context, key string) (func(), error)
	// Revision identifies the current transcript file for idle-agent cache validation.
	Revision(key string) (os.FileInfo, error)
	// GetOrCreate returns an independent snapshot, creating a persisted empty session if needed.
	GetOrCreate(key string) (*Session, error)
	Save(session *Session) error
	// AppendMessage commits one row to disk.
	AppendMessage(key string, msg Message) error
	// Reset clears the transcript while preserving session metadata.
	Reset(key string) error
	List() []SessionInfo
}

// fileSessionStore implements SessionStore with JSONL persistence
type fileSessionStore struct {
	sessionsDir string
	mu          sync.RWMutex
}

// NewFileSessionStore creates a new file-based session store
func NewFileSessionStore(sessionsDir string) (SessionStore, error) {
	if err := os.MkdirAll(sessionsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create sessions dir: %w", err)
	}
	return &fileSessionStore{sessionsDir: sessionsDir}, nil
}

func (s *fileSessionStore) sessionFile(key string) string {
	// Fixed-width lowercase names also distinguish keys on case-insensitive filesystems.
	return filepath.Join(s.sessionsDir, fmt.Sprintf("%x.jsonl", sha256.Sum256([]byte(key))))
}

func (s *fileSessionStore) LockTurn(ctx context.Context, key string) (func(), error) {
	lock := flock.New(s.sessionFile(key) + ".lock")
	if _, err := lock.TryLockContext(ctx, 25*time.Millisecond); err != nil {
		return nil, err
	}
	return func() { _ = lock.Close() }, nil
}

func (s *fileSessionStore) Revision(key string) (os.FileInfo, error) {
	return os.Stat(s.sessionFile(key))
}

func newSession(key string) *Session {
	now := time.Now()
	return &Session{Key: key, Messages: []Message{}, CreatedAt: now, UpdatedAt: now, Metadata: make(map[string]any)}
}

func (s *fileSessionStore) GetOrCreate(key string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var messages []Message
	sess, err := s.read(key, func(msg Message) { messages = append(messages, msg) })
	if err == nil {
		sess.Messages = messages
		return sess, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	sess = newSession(key)
	if err := s.replaceLocked(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *fileSessionStore) read(key string, visit func(Message)) (*Session, error) {
	sess, err := scanSessionFile(s.sessionFile(key), visit)
	if err == nil && sess.Key != key {
		return nil, fmt.Errorf("session metadata key %q does not match requested key %q", sess.Key, key)
	}
	return sess, err
}

type sessionHeader struct {
	Type      string         `json:"_type"`
	Key       string         `json:"key"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	Metadata  map[string]any `json:"metadata"`
}

// scanSessionFile reads the metadata, then streams each message to visit.
// A nil visitor reads only metadata, as needed when resetting a session.
func scanSessionFile(path string, visit func(Message)) (*Session, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("read session header: %w", err)
	}
	var header sessionHeader
	if err := jsonutil.Unmarshal(line, &header); err != nil {
		return nil, fmt.Errorf("decode session header: %w", err)
	}
	if header.Type != "metadata" {
		return nil, fmt.Errorf("missing session metadata in %q", path)
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// Appending a message updates the file without rewriting the header.
	if modified := info.ModTime(); modified.After(header.UpdatedAt) {
		header.UpdatedAt = modified
	}
	if header.Metadata == nil {
		header.Metadata = make(map[string]any)
	}
	sess := &Session{Key: header.Key, CreatedAt: header.CreatedAt, UpdatedAt: header.UpdatedAt, Metadata: header.Metadata}
	if visit == nil {
		return sess, nil
	}
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var msg Message
			if err := jsonutil.Unmarshal(line, &msg); err != nil {
				slog.Warn("failed to unmarshal session line", "path", path, "error", err)
			} else {
				visit(msg)
			}
		}
		if readErr == io.EOF {
			return sess, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}

func (s *fileSessionStore) Save(session *Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := *session
	next.UpdatedAt = time.Now()
	return s.replaceLocked(&next)
}

func (s *fileSessionStore) Reset(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, err := s.read(key, nil)
	if os.IsNotExist(err) {
		sess = newSession(key)
	} else if err != nil {
		return err
	}
	sess.Messages = nil
	sess.UpdatedAt = time.Now()
	return s.replaceLocked(sess)
}

// replaceLocked publishes a complete JSONL file by same-directory rename.
func (s *fileSessionStore) replaceLocked(sess *Session) error {
	file, err := os.CreateTemp(s.sessionsDir, ".session-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	w := bufio.NewWriter(file)
	err = writeMetadataLine(w, sess)
	for _, msg := range sess.Messages {
		if err != nil {
			break
		}
		err = writeMessageLine(w, msg)
	}
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), s.sessionFile(sess.Key))
}

func (s *fileSessionStore) AppendMessage(key string, msg Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := os.OpenFile(s.sessionFile(key), os.O_RDWR|os.O_APPEND, 0600)
	if os.IsNotExist(err) {
		sess := newSession(key)
		sess.Messages = []Message{msg}
		return s.replaceLocked(sess)
	}
	if err != nil {
		return err
	}
	return errors.Join(appendLine(file, data), file.Close())
}

func appendLine(file *os.File, data []byte) error {
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], size-1); err != nil {
			return err
		}
		// Isolate any incomplete final record left by an interrupted writer.
		if last[0] != '\n' {
			data = append([]byte{'\n'}, data...)
		}
	}
	if _, err = file.Write(append(data, '\n')); err == nil {
		err = file.Sync()
	}
	if err != nil {
		return errors.Join(err, file.Truncate(size))
	}
	return nil
}

func writeMetadataLine(w io.Writer, session *Session) error {
	meta := sessionHeader{
		Type: "metadata", Key: session.Key, CreatedAt: session.CreatedAt,
		UpdatedAt: session.UpdatedAt, Metadata: session.Metadata,
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal metadata: %w", err)
	}
	if _, err := w.Write(metaBytes); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		return fmt.Errorf("write metadata newline: %w", err)
	}
	return nil
}

func writeMessageLine(w io.Writer, msg Message) error {
	msgBytes, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}
	if _, err := w.Write(msgBytes); err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		return fmt.Errorf("write message newline: %w", err)
	}
	return nil
}

func (s *fileSessionStore) List() []SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var infos []SessionInfo
	files, err := os.ReadDir(s.sessionsDir)
	if err != nil {
		slog.Warn("failed to list sessions", "error", err)
		return nil
	}
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".jsonl" {
			continue
		}
		path := filepath.Join(s.sessionsDir, file.Name())
		var info SessionInfo
		sess, err := scanSessionFile(path, func(msg Message) {
			info.MessageCount++
			if msg.Role == "user" {
				info.LastMessagePreview = compactPreview(msg.Content.Text(), 120)
			}
		})
		if err != nil {
			slog.Warn("failed to read session for listing", "path", path, "error", err)
			continue
		}
		if path == s.sessionFile(sess.Key) {
			info.Key, info.CreatedAt, info.UpdatedAt = sess.Key, sess.CreatedAt, sess.UpdatedAt
			infos = append(infos, info)
		}
	}
	sort.SliceStable(infos, func(i, j int) bool {
		if !infos[i].UpdatedAt.Equal(infos[j].UpdatedAt) {
			return infos[i].UpdatedAt.After(infos[j].UpdatedAt)
		}
		return infos[i].Key < infos[j].Key
	})
	return infos
}

func compactPreview(text string, maxRunes int) string {
	text = strings.Join(strings.Fields(text), " ")
	if maxRunes <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
