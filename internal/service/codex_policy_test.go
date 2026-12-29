package service

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/blackpaw-studio/leo/internal/codexapp"
	"github.com/blackpaw-studio/leo/internal/codexapp/apptest"
)

const (
	configAsAsked = `{"config":{"approval_policy":"never","sandbox_mode":"workspace-write"}}`
	threadAsAsked = `{"approvalPolicy":"never","sandbox":{"type":"workspaceWrite"}}`

	configApproveForMe = `{"config":{"approval_policy":"on-request","approvals_reviewer":"auto_review","sandbox_mode":"workspace-write"}}`
	threadApproveForMe = `{"approvalPolicy":"on-request","approvalsReviewer":"auto_review","sandbox":{"type":"workspaceWrite"}}`
)

func approvingForMe(s *spawnSpec) { s.ClaudeArgs = []string{"--approve-for-me"} }

func TestAskedCodexPolicy(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want codexPolicy
	}{
		{[]string{"-a", "never", "--model", "m", "--sandbox", "read-only", "-c", `developer_instructions="sandbox_mode=x"`}, codexPolicy{approval: "never", sandbox: "read-only"}},
		{[]string{"resume", "t-1", "-a", "never"}, codexPolicy{approval: "never"}},
		{[]string{"--approve-for-me"}, codexPolicy{approval: "on-request", sandbox: "workspace-write", reviewer: "auto_review"}},
		{[]string{"--approve-for-me", "-c", `sandbox_mode="danger-full-access"`, "-c", `approval_policy="never"`, "-c", `approvals_reviewer="user"`},
			codexPolicy{approval: "on-request", sandbox: "workspace-write", reviewer: "auto_review"}},
		// These run without an app-server.
		{[]string{"--approve-for-me", "--sandbox", "danger-full-access"}, codexPolicy{}},
		{[]string{"--search"}, codexPolicy{}},
	} {
		if got := askedCodexPolicy(tc.args); got != tc.want {
			t.Errorf("askedCodexPolicy(%q) = %+v, want %+v", tc.args, got, tc.want)
		}
	}
}

type policyCase struct {
	name           string
	status         codexapp.Status
	config, thread string
	want           []string // what the warning says; none for no warning
}

// The agent runs `-a never --sandbox workspace-write`.
func TestCodexPolicyOfAFreshLaunchIsChecked(t *testing.T) {
	for _, tc := range []policyCase{
		{"as asked", usedThread("t-1"), configAsAsked, threadAsAsked, nil},
		{"thread sandbox is looser", usedThread("t-1"), configAsAsked, `{"approvalPolicy":"never","sandbox":{"type":"dangerFullAccess"}}`,
			[]string{"sandbox is danger-full-access, not workspace-write"}},
		{"thread approval differs", usedThread("t-1"), configAsAsked, `{"approvalPolicy":"on-request","sandbox":{"type":"workspaceWrite"}}`,
			[]string{"approval policy is on-request, not never"}},
		{"thread approval is granular", usedThread("t-1"), configAsAsked, `{"approvalPolicy":{"granular":{}},"sandbox":{"type":"workspaceWrite"}}`,
			[]string{"approval policy is granular, not never"}},
		// A thread without a turn cannot be read, but the server's settings can.
		{"server ignored both", freshThread("t-1"), `{"config":{"approval_policy":null}}`, threadAsAsked,
			[]string{"approval policy is unset, not never", "sandbox is unset, not workspace-write"}},
		// Leo asks for no reviewer here, so config.toml may name any.
		{"thread has a reviewer", usedThread("t-1"), configAsAsked, `{"approvalPolicy":"never","approvalsReviewer":"user","sandbox":{"type":"workspaceWrite"}}`, nil},
		{"server has a reviewer", freshThread("t-1"), `{"config":{"approval_policy":"never","approvals_reviewer":"auto_review","sandbox_mode":"workspace-write"}}`, threadAsAsked, nil},
	} {
		tc.run(t)
	}
}

func TestCodexPolicyOfApproveForMeIsChecked(t *testing.T) {
	for _, tc := range []policyCase{
		{"as asked", usedThread("t-1"), configApproveForMe, threadApproveForMe, nil},
		{"new thread as asked", freshThread("t-1"), configApproveForMe, threadApproveForMe, nil},
		{"thread reviewer differs", usedThread("t-1"), configApproveForMe, `{"approvalPolicy":"on-request","approvalsReviewer":"user","sandbox":{"type":"workspaceWrite"}}`,
			[]string{"approvals reviewer is user, not auto_review"}},
		{"server reviewer differs", freshThread("t-1"), `{"config":{"approval_policy":"on-request","approvals_reviewer":"user","sandbox_mode":"workspace-write"}}`, threadApproveForMe,
			[]string{"approvals reviewer is user, not auto_review"}},
		{"server has no reviewer", freshThread("t-1"), `{"config":{"approval_policy":"on-request","approvals_reviewer":null,"sandbox_mode":"workspace-write"}}`, threadApproveForMe,
			[]string{"approvals reviewer is unset, not auto_review"}},
		// Logged, as for a thread that does not say what its sandbox is.
		{"thread does not say", usedThread("t-1"), configApproveForMe, `{"approvalPolicy":"on-request","sandbox":{"type":"workspaceWrite"}}`, nil},
	} {
		tc.run(t, approvingForMe)
	}
}

func (tc policyCase) run(t *testing.T, change ...func(*spawnSpec)) {
	t.Run(tc.name, func(t *testing.T) {
		f := newCodexFixture(t, true, "")
		warnings := make(chan string, 4)
		f.sv.CodexRouter().OnWarning(func(agent, text string) { warnings <- agent + ": " + text })
		f.spawn(change...)
		w := f.wrap(f.launched(1), codexapp.Status{})
		w.reports(tc.config, tc.thread)
		configRead := w.signalsConfigRead(tc.config)
		if err := f.slot().current().launch.WriteStatus(tc.status); err != nil {
			t.Fatal(err)
		}
		if tc.want == nil {
			if tc.status.Used {
				w.takesATurn("t-1")
			} else {
				receive(t, configRead, "the first check")
				threadActive(w.srv.Accept(), "t-1")
			}
			f.policyChecked()
			none(t, warnings, "warned")
			return
		}
		got := receive(t, warnings, "the warning")
		for _, want := range append(tc.want, codexTestAgent+": ") {
			if !strings.Contains(got, want) {
				t.Errorf("warning %q does not say %q", got, want)
			}
		}
		f.policyChecked()
		none(t, warnings, "warned twice")
	})
}

// The TUI starts its threads with settings of its own, so a thread is checked
// as soon as its first turn makes it readable.
func TestCodexPolicyOfANewThreadIsCheckedAtItsFirstTurn(t *testing.T) {
	f := newCodexFixture(t, true, "")
	warnings := make(chan string, 4)
	f.sv.CodexRouter().OnWarning(func(_, text string) { warnings <- text })
	f.spawn()
	launch := f.launched(1)
	w := f.wrap(launch, codexapp.Status{})
	w.reports(configAsAsked, `{"approvalPolicy":"never","sandbox":{"type":"dangerFullAccess"}}`)
	configRead := w.signalsConfigRead(configAsAsked)
	if err := launch.WriteStatus(freshThread("t-1")); err != nil {
		t.Fatal(err)
	}
	receive(t, configRead, "the first check")
	none(t, warnings, "warned before the thread could be read")
	threadActive(w.srv.Accept(), "t-1")
	if got := receive(t, warnings, "the warning"); !strings.Contains(got, "sandbox is danger-full-access") {
		t.Errorf("warning = %q", got)
	}
}

// A resumed thread can be read before the TUI has loaded it, and then shows the
// server's own settings instead of what the TUI will run it with.
func TestCodexPolicyOfAResumedThreadIsCheckedAgainAfterATurn(t *testing.T) {
	f := newCodexFixture(t, true, "")
	warnings := make(chan string, 4)
	f.sv.CodexRouter().OnWarning(func(_, text string) { warnings <- text })
	f.spawn()
	launch := f.launched(1)
	w := f.wrap(launch, codexapp.Status{})
	read := make(chan struct{}, 64)
	w.srv.Handle("thread/resume", func(c apptest.Call) {
		c.Reply(json.RawMessage(threadAsAsked))
		read <- struct{}{}
	})
	if err := launch.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	receive(t, read, "the session's subscription")
	receive(t, read, "the first check")
	w.reports(configAsAsked, `{"approvalPolicy":"never","sandbox":{"type":"dangerFullAccess"}}`)
	w.takesATurn("t-1")
	if got := receive(t, warnings, "the warning"); !strings.Contains(got, "sandbox is danger-full-access") {
		t.Errorf("warning = %q", got)
	}
	f.policyChecked()
	none(t, warnings, "warned twice")
}

func TestCodexReviewerOfAResumedThreadIsCheckedAgainAfterATurn(t *testing.T) {
	f := newCodexFixture(t, true, "")
	warnings := make(chan string, 4)
	f.sv.CodexRouter().OnWarning(func(_, text string) { warnings <- text })
	f.spawn(approvingForMe)
	launch := f.launched(1)
	w := f.wrap(launch, codexapp.Status{})
	read := make(chan struct{}, 64)
	w.srv.Handle("thread/resume", func(c apptest.Call) {
		c.Reply(json.RawMessage(threadApproveForMe))
		read <- struct{}{}
	})
	if err := launch.WriteStatus(usedThread("t-1")); err != nil {
		t.Fatal(err)
	}
	receive(t, read, "the session's subscription")
	receive(t, read, "the first check")
	w.reports(configApproveForMe, `{"approvalPolicy":"on-request","approvalsReviewer":"user","sandbox":{"type":"workspaceWrite"}}`)
	w.takesATurn("t-1")
	if got := receive(t, warnings, "the warning"); !strings.Contains(got, "approvals reviewer is user, not auto_review") {
		t.Errorf("warning = %q", got)
	}
	f.policyChecked()
	none(t, warnings, "warned twice")
}

// By the time a later daemon adopts the launch, whoever is at the TUI may have
// changed its permissions on purpose.
func TestCodexPolicyOfAnAdoptedLaunchIsNotChecked(t *testing.T) {
	f := newCodexFixture(t, true, "")
	f.adopted(usedThread("t-1"))
	f.settled()
	if f.slot().current().check != nil {
		t.Error("an adopted launch is checked")
	}
}

// reports sets what codex says of its settings.
func (w *fakeWrapper) reports(config, thread string) {
	w.srv.Handle("config/read", func(c apptest.Call) { c.Reply(json.RawMessage(config)) })
	w.srv.Handle("thread/resume", func(c apptest.Call) { c.Reply(json.RawMessage(thread)) })
}

// signalsConfigRead answers config/read with config and says when it has. A new
// launch's check asks only once it has seen that its thread has had no turn, so
// a thread made active after that is read at its first turn.
func (w *fakeWrapper) signalsConfigRead(config string) <-chan struct{} {
	read := make(chan struct{}, 64)
	w.srv.Handle("config/read", func(c apptest.Call) {
		c.Reply(json.RawMessage(config))
		read <- struct{}{}
	})
	return read
}

// takesATurn has thread finish a turn that started after its launch did.
func (w *fakeWrapper) takesATurn(thread string) {
	w.srv.Handle("thread/turns/list", func(c apptest.Call) {
		started := time.Now().Add(time.Minute).Unix()
		c.Reply(map[string]any{"data": []codexapp.Turn{{ID: "turn-new", Status: codexapp.TurnCompleted, StartedAt: started}}})
	})
	w.srv.Accept().Notify("turn/completed", map[string]any{"threadId": thread})
}

// policyChecked waits for the current launch's check to end.
func (f *codexFixture) policyChecked() {
	f.t.Helper()
	receive(f.t, f.slot().current().checked, "the policy check")
}
