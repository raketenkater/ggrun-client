package main

import (
	"slices"
	"strings"
	"testing"
)

func TestEffortFlagIsValidated(t *testing.T) {
	o, err := launchOptionsFor([]string{"--effort", "max", "--", "-p", "hi"})
	if err != nil || o.effort != "max" || strings.Join(o.args, " ") != "-p hi" {
		t.Fatalf("--effort max: %+v %v", o, err)
	}
	for _, bad := range [][]string{{"--effort"}, {"--effort", "turbo"}, {"--effort", "auto"}} {
		if _, err := launchOptionsFor(bad); err == nil {
			t.Errorf("%v must be rejected", bad)
		}
	}
}

func TestWithEffortOverridesInheritedAndServerEffort(t *testing.T) {
	env := []string{"A=1", "CLAUDE_CODE_EFFORT_LEVEL=xhigh", "B=2"}
	got := withEffort(env, "medium")
	if slices.Contains(got, "CLAUDE_CODE_EFFORT_LEVEL=xhigh") || !slices.Contains(got, "CLAUDE_CODE_EFFORT_LEVEL=medium") || len(got) != 3 {
		t.Fatalf("withEffort = %v", got)
	}
	if got := withEffort(env, ""); strings.Join(got, ",") != strings.Join(env, ",") {
		t.Fatalf("no choice must leave the environment alone: %v", got)
	}
}

func TestEffortSettingCyclesAndReachesLaunch(t *testing.T) {
	seen := []string{}
	for e := nextEffort(""); e != ""; e = nextEffort(e) {
		seen = append(seen, e)
	}
	if strings.Join(seen, ",") != strings.Join(effortLevels, ",") {
		t.Fatalf("cycle = %v, want %v then back to the server default", seen, effortLevels)
	}
	m := &tuiModel{settings: clientSettings{Effort: "high"}}
	if args := strings.Join(m.launchArgs("default", false), " "); !strings.Contains(args, "--effort high") {
		t.Fatalf("launch args miss the chosen effort: %s", args)
	}
	m.settings.Effort = ""
	if args := strings.Join(m.launchArgs("default", false), " "); strings.Contains(args, "--effort") {
		t.Fatalf("server default must pass no --effort: %s", args)
	}
	if _, err := launchOptionsFor(m.launchArgs("default", true)); err != nil {
		t.Fatal(err)
	}
}

func TestWithEffortReplacesAnyCaseOfTheVariable(t *testing.T) {
	got := withEffort([]string{"claude_code_effort_level=xhigh", "A=1"}, "low")
	if len(got) != 2 || got[1] != "CLAUDE_CODE_EFFORT_LEVEL=low" {
		t.Fatalf("withEffort = %v", got)
	}
}
