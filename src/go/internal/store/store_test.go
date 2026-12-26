package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/outof0/anypick/go/internal/db"
	"github.com/outof0/anypick/go/internal/slug"
)

func testStore(t *testing.T) *AccountStore {
	t.Helper()
	root := t.TempDir()
	database, err := db.Open(root)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return New(root, database)
}

func meta(provider, name string) Meta {
	return Meta{Name: name, Provider: provider, CreatedAt: nowISO(), UpdatedAt: nowISO()}
}

func TestUpdateSnapshotRetriesCommitWithoutRepeatingTheRefresh(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	draft, _, err := s.PrepareSnapshot("grok", "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(draft, "auth.json"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := meta("grok", "work")
	m.Label = "Display name"
	if err := s.WriteMetaContext(ctx, m, draft); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`CREATE TRIGGER reject_refresh BEFORE DELETE ON account_snapshot_files
		BEGIN SELECT RAISE(ABORT,'test write failure'); END`); err != nil {
		t.Fatal(err)
	}
	exchanges := 0
	editor := func(_ context.Context, dir string) error {
		path := filepath.Join(dir, "auth.json")
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) == "new" {
			return err
		}
		exchanges++
		return os.WriteFile(path, []byte("new"), 0o600)
	}
	if err := s.UpdateSnapshot(ctx, "grok", "work", editor); err == nil {
		t.Fatal("expected the first snapshot commit to fail")
	}
	if _, err := s.DB.Exec(`DROP TRIGGER reject_refresh`); err != nil {
		t.Fatal(err)
	}
	// A native restore/export reads through Require without invoking the
	// proxy's refresh callback again.
	a, err := s.Require(ctx, "grok", "work")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(a.SnapshotDir, "auth.json"))
	if err != nil || string(content) != "new" || a.Meta.Label != m.Label || exchanges != 1 {
		t.Fatalf("retry did not keep the refreshed grant (exchanges: %d, read: %v)", exchanges, err)
	}
}

// INVARIANT #4: writeMeta is the atomic commit point. A failed ingest must
// leave the previous snapshot rows + metadata exactly as they were.
func TestWriteMetaAtomicCommit(t *testing.T) {
	s := testStore(t)

	snap1, _, err := s.PrepareSnapshot("grok", "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap1, "auth.json"), []byte(`{"v":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMetaContext(context.Background(), meta("grok", "work"), snap1); err != nil {
		t.Fatal(err)
	}

	// Second save whose staging path becomes an unreadable file mid-flight →
	// the transaction rolls back and the first snapshot survives.
	snap2, _, err := s.PrepareSnapshot("grok", "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(snap2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap2, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMetaContext(context.Background(), Meta{Name: "work", Provider: "grok"}, snap2); err == nil {
		t.Fatal("expected ingest failure to abort commit")
	}

	got, err := s.Get(context.Background(), "grok", "work")
	if err != nil || got == nil {
		t.Fatalf("account vanished after failed write: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(got.SnapshotDir, "auth.json"))
	if err != nil || string(content) != `{"v":1}` {
		t.Fatalf("previous snapshot not preserved: %q %v", content, err)
	}
}

func TestWriteMetaReplacesSnapshotAtomically(t *testing.T) {
	s := testStore(t)
	snap, _, err := s.PrepareSnapshot("codex", "personal")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "auth.json"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMetaContext(context.Background(), meta("codex", "personal"), snap); err != nil {
		t.Fatal(err)
	}

	snap2, _, err := s.PrepareSnapshot("codex", "personal")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap2, "auth.json"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap2, "extra.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMetaContext(context.Background(), meta("codex", "personal"), snap2); err != nil {
		t.Fatal(err)
	}

	got, err := s.Require(context.Background(), "codex", "personal")
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join(got.SnapshotDir, "auth.json"))
	if err != nil || string(old) != "new" {
		t.Fatalf("snapshot not replaced: %q %v", old, err)
	}
	if _, err := os.Stat(filepath.Join(got.SnapshotDir, "extra.txt")); err != nil {
		t.Fatal("added file missing after re-ingest")
	}
	rows := 0
	if err := s.DB.QueryRow(
		`SELECT COUNT(*) FROM account_snapshot_files WHERE provider='codex' AND account='personal'`,
	).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("blob rows = %d err=%v, want 2", rows, err)
	}
}

func TestDeleteClearsActivePointer(t *testing.T) {
	s := testStore(t)
	snap, _, err := s.PrepareSnapshot("gemini", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteMetaContext(context.Background(), meta("gemini", "a"), snap); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActiveContext(context.Background(), "gemini", "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteContext(context.Background(), "gemini", "a"); err != nil {
		t.Fatal(err)
	}
	active, err := s.GetActive(context.Background(), "gemini")
	if err != nil || active != "" {
		t.Fatalf("active pointer survived delete: %q %v", active, err)
	}
	if _, err := s.Require(context.Background(), "gemini", "a"); err == nil {
		t.Fatal("account still present after delete")
	}
}

func TestPatchMeta(t *testing.T) {
	s := testStore(t)
	snap, _, _ := s.PrepareSnapshot("grok", "w")
	_ = os.WriteFile(filepath.Join(snap, "f"), []byte("x"), 0o600)
	if err := s.WriteMetaContext(context.Background(), meta("grok", "w"), snap); err != nil {
		t.Fatal(err)
	}
	next, err := s.PatchMetaContext(context.Background(), "grok", "w", MetaPatch{LabelSet: true, Label: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	if next.Label != "Work" {
		t.Fatalf("label = %q", next.Label)
	}
	got, _ := s.Require(context.Background(), "grok", "w")
	if got.Meta.Label != "Work" {
		t.Fatalf("stored label = %q", got.Meta.Label)
	}
}

func TestNormalizeSlugParity(t *testing.T) {
	cases := map[string]string{
		"Kiro Key - 1k": "kiro-key-1k",
		"Work Team":     "work-team",
		"café":          "cafe",
		"a/b\\c":        "a-b-c",
		"..hidden..":    "hidden",
		"--leading--":   "leading",
	}
	for in, want := range cases {
		got, err := normalizeAccountNameErr(in)
		if err != nil {
			t.Errorf("normalize(%q) error: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := normalizeAccountNameErr("///"); err == nil {
		t.Error("empty slug must error")
	}
}

func normalizeAccountNameErr(raw string) (string, error) { return slug.AccountName(raw) }
