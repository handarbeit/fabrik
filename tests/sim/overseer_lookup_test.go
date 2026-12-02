package sim

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/handarbeit/fabrik/internal/localapi"
)

// The overseer live lookup (#2644, ADR 2644): an issue added to Backlog is acted
// on before any poll has cached it. Parallel like the other overseer scenarios
// (per-Engine seams), BoardCache for the project id the actions take.

func lookupEnv(t *testing.T) *Env {
	t.Helper()
	yolo := false
	env := NewEnv(t, EnvOptions{Stages: triageStages(), BoardCache: true, Yolo: &yolo, StartTime: time.Now()})
	t.Cleanup(env.Engine.RegisterObservers())
	RunPolls(t, env, 2) // board metadata (project id, status field) is loaded; the board is empty
	return env
}

func TestOverseerLookupSetAutonomyThenPromoteOnANeverPolledBacklogItem(t *testing.T) {
	t.Parallel()
	env := lookupEnv(t)
	num := FileIssue(t, env, "fresh", "body", "Backlog") // no poll after this
	act := env.Engine.OverseerActorForTest()
	ref := env.OwnerRepo + "#" + strconv.Itoa(num)

	res, err := act.SetAutonomy(localapi.SetAutonomyParams{Subscriber: "overseer", Issue: ref, Mode: "cruise"})
	if err != nil {
		t.Fatalf("SetAutonomy on a never-polled item: %v", err)
	}
	if !res.Changed || res.AuditComment != localapi.AuditPosted {
		t.Fatalf("set_autonomy result = %+v", res)
	}
	if !hasLabel(IssueLabels(t, env, num), "fabrik:cruise") {
		t.Fatal("cruise label not applied")
	}
	specify := env.Claude.StageCallCount("Specify")
	res, err = act.Promote(localapi.PromoteParams{Subscriber: "overseer", Issue: ref, To: "Specify"})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if !res.Changed || res.AuditComment != localapi.AuditPosted {
		t.Fatalf("promote result = %+v", res)
	}
	if got := projectItem(t, env, num).Status; got != "Specify" {
		t.Fatalf("board status = %q, want Specify", got)
	}
	audits := auditComments(t, env, num)
	if len(audits) != 2 || !strings.Contains(audits[0], "set_autonomy") || !strings.Contains(audits[1], "promote") {
		t.Fatalf("audit comments = %q", audits)
	}
	WaitForIssueLabel(t, env, num, "stage:Specify:complete", 80)
	if got := env.Claude.StageCallCount("Specify"); got <= specify {
		t.Errorf("the promoted item was not dispatched (Specify calls %d -> %d)", specify, got)
	}
}

func TestOverseerLookupPromoteIsTheFirstCall(t *testing.T) {
	t.Parallel()
	env := lookupEnv(t)
	num := FileIssue(t, env, "fresh", "body", "Backlog")
	if _, err := env.Engine.OverseerActorForTest().Promote(localapi.PromoteParams{Subscriber: "overseer", Issue: strconv.Itoa(num), To: "Specify"}); err != nil {
		t.Fatalf("Promote as the first call: %v", err)
	}
	if got := projectItem(t, env, num).Status; got != "Specify" {
		t.Fatalf("board status = %q", got)
	}
}

func TestOverseerLookupMoveParkedOnANeverPolledItem(t *testing.T) {
	t.Parallel()
	env := lookupEnv(t)
	num := FileIssue(t, env, "fresh", "body", "Triage")
	if _, err := env.Engine.OverseerActorForTest().MoveParked(localapi.MoveParkedParams{Subscriber: "overseer", Issue: strconv.Itoa(num), To: "Backlog"}); err != nil {
		t.Fatalf("MoveParked: %v", err)
	}
	if got := projectItem(t, env, num).Status; got != "Backlog" {
		t.Fatalf("board status = %q", got)
	}
}

// An issue that exists but is not on the board is refused, writing nothing.
func TestOverseerLookupOffBoardIssueIsRefused(t *testing.T) {
	t.Parallel()
	env := lookupEnv(t)
	// CreateIssue makes an issue that is in the repository but on no board.
	num, _, err := env.Sim.Sim().CreateIssue(env.Owner, env.Repo, "off board", "body", nil)
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	act := env.Engine.OverseerActorForTest()
	for _, call := range []func() error{
		func() error {
			_, err := act.SetAutonomy(localapi.SetAutonomyParams{Subscriber: "overseer", Issue: strconv.Itoa(num), Mode: "cruise"})
			return err
		},
		func() error {
			_, err := act.Promote(localapi.PromoteParams{Subscriber: "overseer", Issue: strconv.Itoa(num), To: "Specify"})
			return err
		},
	} {
		var pe *localapi.Error
		err := call()
		if !errors.As(err, &pe) || !strings.Contains(pe.Message, "not on the board") {
			t.Fatalf("want a not-on-the-board refusal, got %v", err)
		}
	}
	if n := len(auditComments(t, env, num)); n != 0 {
		t.Errorf("a refused action posted %d audit comments", n)
	}
	if hasLabel(IssueLabels(t, env, num), "fabrik:cruise") {
		t.Error("a refused action wrote a label")
	}
}

// A failed live read refuses, naming the error, and writes nothing.
func TestOverseerLookupReadFailureFailsClosed(t *testing.T) {
	t.Parallel()
	env := lookupEnv(t)
	num := FileIssue(t, env, "fresh", "body", "Backlog")
	env.Sim.Faults().FailAlways("LookupIssueProjectItem", errors.New("github is down"))
	_, err := env.Engine.OverseerActorForTest().SetAutonomy(localapi.SetAutonomyParams{Subscriber: "overseer", Issue: strconv.Itoa(num), Mode: "cruise"})
	var pe *localapi.Error
	if !errors.As(err, &pe) || pe.Code != localapi.CodeRefused || !strings.Contains(pe.Message, "github is down") {
		t.Fatalf("want a refusal naming the error, got %v", err)
	}
	if hasLabel(IssueLabels(t, env, num), "fabrik:cruise") {
		t.Error("a failed lookup still wrote a label")
	}
}

// Non-vacuity: with the live lookup neutralised the same flow fails.
func TestOverseerLookupNeutralisedFailsTheFlow(t *testing.T) {
	t.Parallel()
	env := lookupEnv(t)
	env.Engine.SetOverseerLiveLookupDisabledForTest(true)
	num := FileIssue(t, env, "fresh", "body", "Backlog")
	_, err := env.Engine.OverseerActorForTest().SetAutonomy(localapi.SetAutonomyParams{Subscriber: "overseer", Issue: strconv.Itoa(num), Mode: "cruise"})
	var pe *localapi.Error
	if !errors.As(err, &pe) || pe.Code != localapi.CodeNotFound {
		t.Fatalf("neutralised: want not_found, got %v", err)
	}
}
