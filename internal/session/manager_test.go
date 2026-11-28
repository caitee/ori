package session

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFileSessionStoreListScansDiskAndSortsByUpdatedAt(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatalf("NewFileSessionStore: %v", err)
	}

	older := &Session{
		Key:       "cli:older",
		CreatedAt: time.Date(2026, 5, 14, 10, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 5, 14, 10, 1, 0, 0, time.UTC),
		Metadata:  map[string]any{},
		Messages: []Message{
			{Role: "user", Content: Text("first question")},
			{Role: "assistant", Content: Text("first answer")},
		},
	}
	newer := &Session{
		Key:       "cli:newer",
		CreatedAt: time.Date(2026, 5, 15, 9, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 5, 15, 9, 2, 0, 0, time.UTC),
		Metadata:  map[string]any{},
		Messages: []Message{
			{Role: "user", Content: Text("line one\nline two")},
			{Role: "assistant", Content: Text("answer")},
			{Role: "user", Content: Text("latest user prompt")},
		},
	}
	if err := store.Save(older); err != nil {
		t.Fatalf("Save older: %v", err)
	}
	if err := store.Save(newer); err != nil {
		t.Fatalf("Save newer: %v", err)
	}

	reloaded, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatalf("NewFileSessionStore reload: %v", err)
	}
	infos := reloaded.List()

	if len(infos) != 2 {
		t.Fatalf("expected 2 sessions from disk, got %+v", infos)
	}
	if infos[0].Key != "cli:newer" || infos[1].Key != "cli:older" {
		t.Fatalf("expected newest first, got %+v", infos)
	}
	if infos[0].MessageCount != 3 {
		t.Fatalf("newer message count = %d; want 3", infos[0].MessageCount)
	}
	if infos[0].LastMessagePreview != "latest user prompt" {
		t.Fatalf("newer preview = %q; want latest user prompt", infos[0].LastMessagePreview)
	}
}

func TestFileSessionStoreListReflectsSavedSnapshot(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatalf("NewFileSessionStore: %v", err)
	}

	sess, err := store.GetOrCreate("cli:cached")
	if err != nil {
		t.Fatal(err)
	}
	sess.CreatedAt = time.Date(2026, 5, 15, 8, 0, 0, 0, time.UTC)
	sess.UpdatedAt = time.Date(2026, 5, 15, 8, 1, 0, 0, time.UTC)
	sess.Messages = append(sess.Messages, Message{Role: "user", Content: Text("cached prompt")})
	if err := store.Save(sess); err != nil {
		t.Fatalf("Save cached: %v", err)
	}

	infos := store.List()

	if len(infos) != 1 {
		t.Fatalf("expected one merged session, got %+v", infos)
	}
	if infos[0].Key != "cli:cached" {
		t.Fatalf("key = %q; want cli:cached", infos[0].Key)
	}
	if infos[0].LastMessagePreview != "cached prompt" {
		t.Fatalf("preview = %q; want cached prompt", infos[0].LastMessagePreview)
	}
}

func TestFileSessionStoreSeparatesFullKeys(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"a/b", "b", "../b", "B", strings.Repeat("长", 300)}
	for _, key := range keys {
		if err := store.AppendMessage(key, Message{Role: "user", Content: Text(key)}); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.Reset(keys[0]); err != nil {
		t.Fatal(err)
	}
	if got := len(reopened.List()); got != len(keys) {
		t.Fatalf("listed %d distinct sessions, want %d", got, len(keys))
	}
	for i, key := range keys {
		sess, err := reopened.GetOrCreate(key)
		if err != nil || sess.Key != key {
			t.Fatalf("load %q: %+v, %v", key, sess, err)
		}
		if i == 0 {
			if len(sess.Messages) != 0 {
				t.Fatal("reset did not clear the selected session")
			}
		} else if len(sess.Messages) != 1 || sess.Messages[0].Content.Text() != key {
			t.Fatalf("history for %q: %+v", key, sess.Messages)
		}
	}
}

func TestFileSessionStoreListHandlesLargeJSONLLines(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatalf("NewFileSessionStore: %v", err)
	}
	sess, err := store.GetOrCreate("cli:large")
	if err != nil {
		t.Fatal(err)
	}
	sess.CreatedAt = time.Date(2026, 5, 18, 9, 0, 0, 0, time.UTC)
	sess.UpdatedAt = time.Date(2026, 5, 18, 9, 1, 0, 0, time.UTC)
	sess.Messages = append(sess.Messages, Message{
		Role:    "user",
		Content: Text(strings.Repeat("x", 128*1024)),
	})
	if err := store.Save(sess); err != nil {
		t.Fatalf("Save large session: %v", err)
	}

	reloaded, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatalf("NewFileSessionStore reload: %v", err)
	}
	infos := reloaded.List()

	if len(infos) != 1 {
		t.Fatalf("expected large session to be listed, got %+v", infos)
	}
	if infos[0].Key != "cli:large" {
		t.Fatalf("key = %q; want cli:large", infos[0].Key)
	}
	if infos[0].MessageCount != 1 {
		t.Fatalf("message count = %d; want 1", infos[0].MessageCount)
	}
}

func TestFailedSavePreservesTranscriptAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	msg := Message{Role: "assistant", Content: Text("original")}
	if err := store.AppendMessage("chat", msg); err != nil {
		t.Fatal(err)
	}
	msg.Content[0] = Text("mutated input")[0]
	snap, err := store.GetOrCreate("chat")
	if err != nil {
		t.Fatal(err)
	}
	snap.Messages[0].Content[0] = Text("edited snapshot")[0]
	snap.Messages = append(snap.Messages, Message{ProviderState: []byte("{")})
	if err := store.Save(snap); err == nil {
		t.Fatal("invalid row saved")
	}
	got, err := store.GetOrCreate("chat")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 1 || got.Messages[0].Content.Text() != "original" {
		t.Fatalf("snapshot: %+v", got.Messages)
	}
}

func TestConcurrentAppendAndTranscriptReads(t *testing.T) {
	store, err := NewFileSessionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := range 12 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := store.AppendMessage("chat", Message{Role: "user", Content: Text(fmt.Sprint(i))}); err != nil {
				t.Error(err)
			}
			_, err := store.GetOrCreate("chat")
			if err != nil {
				t.Error(err)
			}
			store.List()
		}()
	}
	workers.Wait()
	s, err := store.GetOrCreate("chat")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range s.Messages {
		seen[m.Content.Text()] = true
	}
	if len(s.Messages) != 12 || len(seen) != 12 {
		t.Fatalf("persisted rows: %v", s.Messages)
	}
}

func TestAppendAfterInterruptedFinalLine(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage("chat", Message{Role: "user", Content: Text("first")}); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(store.(*fileSessionStore).sessionFile("chat"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"role":`); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage("chat", Message{Role: "user", Content: Text("second")}); err != nil {
		t.Fatal(err)
	}
	s, err := store.GetOrCreate("chat")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Messages) != 2 || s.Messages[1].Content.Text() != "second" {
		t.Fatalf("recovered rows: %v", s.Messages)
	}
}

func TestFileSessionStoreReadsCurrentDiskHistory(t *testing.T) {
	dir := t.TempDir()
	reader, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := NewFileSessionStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	original, err := reader.GetOrCreate("chat")
	if err != nil {
		t.Fatal(err)
	}
	original.Metadata["label"] = "keep"
	if err := reader.Save(original); err != nil {
		t.Fatal(err)
	}
	if err := writer.AppendMessage("chat", Message{Role: "user", Content: Text("new prompt")}); err != nil {
		t.Fatal(err)
	}
	current, err := reader.GetOrCreate("chat")
	if err != nil {
		t.Fatal(err)
	}
	if len(original.Messages) != 0 || len(current.Messages) != 1 || current.Messages[0].Content.Text() != "new prompt" {
		t.Fatalf("snapshots before and after append: %+v, %+v", original.Messages, current.Messages)
	}
	if err := writer.Reset("chat"); err != nil {
		t.Fatal(err)
	}
	current, err = reader.GetOrCreate("chat")
	if err != nil || len(current.Messages) != 0 || current.Metadata["label"] != "keep" || !current.CreatedAt.Equal(original.CreatedAt) {
		t.Fatalf("snapshot after reset: %+v, %v", current, err)
	}
}
