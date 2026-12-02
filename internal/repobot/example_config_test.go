package repobot

import "testing"

// The shipped example is documentation that can rot: it names the budgets a
// reader will copy. It must load, leave the release duty off, and agree with the
// defaults this package documents.
func TestExampleConfigLoads(t *testing.T) {
	cfg, err := ReadConfig("repo-bot.example.json")
	if err != nil {
		t.Fatalf("the shipped example must load: %v", err)
	}
	if cfg.Release == nil {
		t.Fatal("the example must show the release block")
	}
	if cfg.Release.Enabled {
		t.Fatal("the example must leave the release duty off: enabling it publishes without an opt-in")
	}
	if got, want := cfg.Release.Escalation, escalations(DefaultConfig()); got != want {
		t.Fatalf("example escalation = %d, want the default %d", got, want)
	}
	if got, want := cfg.Release.Attempts, 10; got != want {
		t.Fatalf("example release attempts = %d, want %d", got, want)
	}
	if got, want := cfg.MaxRepairs, DefaultConfig().MaxRepairs; got != want {
		t.Fatalf("example max_repairs = %d, want the default %d", got, want)
	}
}
