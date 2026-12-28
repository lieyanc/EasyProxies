package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGenerateDevAndStableHistory(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		output, err := git(dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return output
	}
	run("init")
	run("config", "user.name", "Release Test")
	run("config", "user.email", "test@example.com")
	run("config", "commit.gpgsign", "false")
	run("config", "tag.gpgsign", "false")
	run("commit", "--allow-empty", "-m", "chore: previous release")
	previous := run("rev-parse", "HEAD")
	run("tag", "v1.0.0")
	run("tag", "dev")
	run("commit", "--allow-empty", "-m", "feat(ota): show [notes] <script> &copy;")
	run("commit", "--allow-empty", "-m", "fix: preserve `commit` links")
	run("commit", "--allow-empty", "-m", "perf(pool): speed up dialer")
	head := run("rev-parse", "HEAD")

	devNotes, err := generate(dir, "dev", "owner/repo", "dev-0001-20261228-"+head[:7], "HEAD", "refs/tags/dev", "2026-12-28T01:02:03Z")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"## Development build",
		"### ✨ Features",
		"### 🐛 Fixes",
		"### ⚡ Improvements",
		"**ota:** show \\[notes\\] \\<script\\> &amp;copy;",
		"preserve \\`commit\\` links",
		"/commit/" + head,
		"/compare/" + previous + "..." + head,
		"Built 2026-12-28 01:02 UTC",
	} {
		if !strings.Contains(devNotes, want) {
			t.Errorf("dev notes missing %q:\n%s", want, devNotes)
		}
	}
	if strings.Contains(devNotes, "previous release") {
		t.Fatal("included commit from previous release")
	}

	stableNotes, err := generate(dir, "stable", "owner/repo", "v1.1.0", "HEAD", "", "2026-12-28T01:02:03Z")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"## Release",
		"`v1.1.0`",
		"Changes since `v1.0.0`.",
		"### ✨ Features",
		"/compare/" + previous + "..." + head,
	} {
		if !strings.Contains(stableNotes, want) {
			t.Errorf("stable notes missing %q:\n%s", want, stableNotes)
		}
	}

	if first, err := generate(dir, "dev", "owner/repo", "dev-test", "HEAD", "refs/tags/missing", ""); err != nil || !strings.Contains(first, "Recent commits") {
		t.Fatalf("first release fallback failed: %v %s", err, first)
	}
	if rebuild, err := generate(dir, "dev", "owner/repo", "dev-test", "HEAD", "HEAD", ""); err != nil || !strings.Contains(rebuild, "Rebuild") || strings.Contains(rebuild, "### ✨ Features") {
		t.Fatalf("rebuild must show only current commit: %v %s", err, rebuild)
	}

	// Rewritten history must fall back cleanly and cap at maxCommits.
	run("checkout", "--orphan", "rewritten")
	run("commit", "--allow-empty", "-m", "feat!: new history")
	if rewritten, err := generate(dir, "dev", "owner/repo", "dev-test", "HEAD", "refs/tags/dev", ""); err != nil || !strings.Contains(rewritten, "Recent commits") || strings.Contains(rewritten, "/compare/") {
		t.Fatalf("non-ancestor baseline must fall back: %v %s", err, rewritten)
	}
	for range maxCommits {
		run("commit", "--allow-empty", "-m", "fix: "+strings.Repeat("&", 300))
	}
	bounded, err := generate(dir, "dev", "owner/repo", "dev-test", "HEAD", "refs/tags/dev", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bounded, "Showing the latest 30 commits") || strings.Contains(bounded, "new history") {
		t.Fatal("long history was not capped to 30 commits")
	}
	payload, err := json.Marshal(map[string]string{"release_notes": bounded})
	if err != nil || len(payload) > 60<<10 {
		t.Fatalf("notes too large for 64 KiB manifest: %d bytes, %v", len(payload), err)
	}
}
