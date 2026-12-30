package assemble

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePriorRecord(t *testing.T, work, status string) {
	t.Helper()
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	record := `{"unit":"pipeline","operation":"golden-first-image","status":"` + status +
		`","date":"2026-12-30T01:18:55.000000+00:00","configuration":{"work":"` + work + `"}}`
	if err := os.WriteFile(filepath.Join(work, "build.json"), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "command-000.log"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A failed run's work folder is moved aside whole and a fresh one made, so starting again just works and the old
// run's logs are neither mixed in nor lost.
func TestClaimWorkFolderMovesEarlierRunAside(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	writePriorRecord(t, work, "failed")
	var said []string
	aside, err := claimWorkFolder(work, func(s string) { said = append(said, s) })
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(work)
	if err != nil || len(entries) != 0 {
		t.Fatalf("fresh work folder: entries=%v err=%v", entries, err)
	}
	if aside == "" {
		t.Fatal("claimWorkFolder returned no aside folder")
	}
	if _, err := os.Stat(filepath.Join(aside, "build.json")); err != nil {
		// the stamp's exact shape is not the point; find the moved folder
		matches, _ := filepath.Glob(work + ".previous-*")
		if len(matches) != 1 {
			t.Fatalf("moved-aside folder: %v (said %v)", matches, said)
		}
		aside = matches[0]
	}
	if data, err := os.ReadFile(filepath.Join(aside, "command-000.log")); err != nil || string(data) != "old" {
		t.Fatalf("earlier run's log kept: %q %v", data, err)
	}
	// and again: a second failure moves aside without colliding with the first
	writePriorRecord(t, work, "failed")
	if _, err := claimWorkFolder(work, nil); err != nil {
		t.Fatal(err)
	}
	if matches, _ := filepath.Glob(work + ".previous-*"); len(matches) != 2 {
		t.Fatalf("two moved-aside folders: %v", matches)
	}
}

func TestClaimWorkFolderRefusesUnrelatedFiles(t *testing.T) {
	work := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := claimWorkFolder(work, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot confirm") {
		t.Fatalf("unrelated files refused: %v", err)
	}
	if data, rerr := os.ReadFile(filepath.Join(work, "notes.txt")); rerr != nil || string(data) != "mine" {
		t.Fatalf("unrelated file untouched: %q %v", data, rerr)
	}
}

func TestClaimWorkFolderEmptyAndFresh(t *testing.T) {
	dir := t.TempDir()
	if _, err := claimWorkFolder(filepath.Join(dir, "work"), nil); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := claimWorkFolder(empty, nil); err != nil {
		t.Fatal(err)
	}
}
