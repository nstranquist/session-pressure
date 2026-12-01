package sessionpressure

import "testing"

func TestCommandLeafVocabulary(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{nil, "snapshot"},
		{[]string{"version"}, "version"},
		{[]string{"--version"}, "version"},
		{[]string{"-V"}, "version"},
		{[]string{"board"}, "board"},
		{[]string{"work", "stats"}, "work.stats"},
		{[]string{"work", "run"}, "work.run"},
		{[]string{"work", "inspect"}, "work.inspect"},
		{[]string{"work", "cancel"}, "work.cancel"},
		{[]string{"cleanup", "claim", "heartbeat"}, "cleanup.claim.heartbeat"},
		{[]string{"policy", "profile", "show"}, "policy.profile.show"},
		{[]string{"storage", "policy", "enable"}, "storage.policy.enable"},
		{[]string{"storage", "policy", "repository", "set", "/Users/example/dev/garrid", "--critical-free", "5GiB"}, "storage.policy.repository.set"},
		{[]string{"storage", "policy", "repository", "clear", "/Users/example/dev/garrid"}, "storage.policy.repository.clear"},
		{[]string{"storage", "policy", "repository", "/Users/example/dev/garrid"}, "storage.policy.repository.unknown"},
		{[]string{"not-real"}, "unknown"},
	}
	for _, tc := range cases {
		if got := CommandLeaf(tc.args); got != tc.want {
			t.Fatalf("CommandLeaf(%v)=%q want %q", tc.args, got, tc.want)
		}
	}
}

func TestCommandLeafFromCLIArgsStopsAtDelimiter(t *testing.T) {
	got := CommandLeafFromCLIArgs([]string{
		"--json", "session", "pressure", "work", "run", "--class", "test", "--", "ndev", "session", "pressure", "status",
	})
	if got != "work.run" {
		t.Fatalf("got %q", got)
	}
	if CommandLeafFromCLIArgs([]string{"session", "pressure", "--version"}) != "version" {
		t.Fatal("session pressure --version should resolve to version leaf")
	}
	if CommandLeafFromCLIArgs([]string{"catalog", "search"}) != "" {
		t.Fatal("non-pressure path should be empty")
	}
}
