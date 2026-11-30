package broker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mechanomythia/iris/internal/approval"
	"github.com/mechanomythia/iris/internal/audit"
	"github.com/mechanomythia/iris/internal/config"
	"github.com/mechanomythia/iris/internal/passthrough"
	"github.com/mechanomythia/iris/internal/protocol"
)

type env struct {
	b        *Broker
	brokerS  string
	controlS string
	auditP   string
	prompts  atomic.Int32
	answer   atomic.Value // string
}

func start(t *testing.T) *env {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "irist")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := config.Default()
	cfg.Approval.Timeout = config.Duration{Duration: 2 * time.Second}
	cfg.Identities = []config.Identity{
		{Tool: "kube", Target: "staging", Scope: "read", Source: config.Source{Static: "kube-token"}},
		{Tool: "aws", Target: "dev", Source: config.Source{Static: `{"Version":1,"AccessKeyId":"AKIA","SecretAccessKey":"x"}`}},
	}
	e := &env{brokerS: filepath.Join(dir, "b.sock"), controlS: filepath.Join(dir, "c.sock"), auditP: filepath.Join(dir, "audit.jsonl")}
	e.answer.Store("15m")
	e.b = New(cfg, "", audit.Open(e.auditP))
	e.b.Hub.Fallback = func(ctx context.Context, r approval.Request) (string, error) {
		e.prompts.Add(1)
		a := e.answer.Load().(string)
		if a == "timeout" {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return a, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := &Server{B: e.b, AllowClaudeControl: true, Logf: t.Logf}
	go func() { _ = srv.Serve(ctx, e.brokerS, e.controlS) }()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(e.controlS); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return e
}

func (e *env) cred(t *testing.T, tool, target string) *protocol.Response {
	t.Helper()
	// Generous client deadline: the timeout case waits for the 2s approval
	// timeout, and loaded CI runners add seconds on top.
	r, err := protocol.Call(e.brokerS, protocol.Request{Op: "credential", Tool: tool, Target: target, PID: 1, Cwd: "/x"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) auditEvents(t *testing.T) []string {
	var out []string
	for _, l := range audit.Open(e.auditP).Tail(0) {
		var a audit.Entry
		_ = json.Unmarshal(l, &a)
		out = append(out, a.Event)
	}
	return out
}

func TestGrantFlow(t *testing.T) {
	e := start(t)
	r := e.cred(t, "kube", "staging")
	if !r.OK || r.Credential.Token != "kube-token" {
		t.Fatalf("first call: %+v", r)
	}
	// Repeat within TTL: silent.
	for i := 0; i < 3; i++ {
		if r := e.cred(t, "kube", "staging"); !r.OK {
			t.Fatal(r.Error)
		}
	}
	if n := e.prompts.Load(); n != 1 {
		t.Fatalf("prompts = %d, want 1", n)
	}
	// Expiry is clamped to the grant.
	if d := time.Until(r.Credential.ExpiresAt); d > 15*time.Minute || d < 14*time.Minute {
		t.Fatalf("expiry not clamped to grant: %v", d)
	}
	// Revoke-all -> next call prompts again.
	var resp protocol.Response
	rr, err := protocol.Call(e.controlS, protocol.Request{Op: "revoke", All: true}, time.Second)
	if err != nil || !rr.OK || rr.Revoked != 1 {
		t.Fatalf("revoke: %v %+v", err, rr)
	}
	_ = resp
	e.answer.Store("deny")
	if r := e.cred(t, "kube", "staging"); r.OK || !strings.Contains(r.Error, "denied") {
		t.Fatalf("expected deny, got %+v", r)
	}
	if n := e.prompts.Load(); n != 2 {
		t.Fatalf("prompts = %d, want 2", n)
	}
	ev := strings.Join(e.auditEvents(t), ",")
	if ev != "grant,issue,issue,issue,issue,revoke,deny" {
		t.Fatalf("audit = %s", ev)
	}
}

func TestOnceAndTimeoutAndUnknown(t *testing.T) {
	e := start(t)
	e.answer.Store("once")
	e.cred(t, "aws", "dev")
	e.cred(t, "aws", "dev")
	if n := e.prompts.Load(); n != 2 {
		t.Fatalf("once should prompt every time, got %d prompts", n)
	}
	e.answer.Store("timeout")
	if r := e.cred(t, "kube", "staging"); r.OK {
		t.Fatal("timeout must deny")
	}
	if r := e.cred(t, "kube", "nope"); r.OK || !strings.Contains(r.Error, "no identity") {
		t.Fatalf("%+v", r)
	}
	ev := e.auditEvents(t)
	if ev[len(ev)-2] != "timeout" || ev[len(ev)-1] != "error" {
		t.Fatalf("audit = %v", ev)
	}
}

func TestUnknownChoiceFailsClosed(t *testing.T) {
	e := start(t)
	e.answer.Store("forever")
	if r := e.cred(t, "kube", "staging"); r.OK {
		t.Fatal("unknown choice must deny")
	}
}

func TestConcurrentRequestsShareOnePrompt(t *testing.T) {
	e := start(t)
	done := make(chan bool, 5)
	for i := 0; i < 5; i++ {
		go func() { done <- e.cred(t, "kube", "staging").OK }()
	}
	for i := 0; i < 5; i++ {
		if !<-done {
			t.Fatal("request failed")
		}
	}
	if n := e.prompts.Load(); n != 1 {
		t.Fatalf("prompts = %d, want 1", n)
	}
}

func TestUIApproval(t *testing.T) {
	e := start(t)
	conn, err := protocol.Call(e.controlS, protocol.Request{Op: "status"}, time.Second)
	if err != nil || conn.Status.UIConnected {
		t.Fatal("no UI expected yet")
	}
	// Connect a fake UI.
	ui, err := dialSub(e.controlS)
	if err != nil {
		t.Fatal(err)
	}
	defer ui.Close()
	go func() {
		for {
			var ev protocol.Event
			if err := ui.Recv(&ev); err != nil {
				return
			}
			if ev.Type == "approval_request" {
				if ev.Label != "kube · staging · read" || len(ev.Options) == 0 || ev.Options[0].Display != "Once" {
					t.Errorf("bad event %+v", ev)
				}
				_ = ui.Send(protocol.Request{Op: "decision", ID: ev.ID, Choice: "1h"})
			}
		}
	}()
	// context from the PreToolUse hook shows up in the request
	_, _ = protocol.Call(e.brokerS, protocol.Request{Op: "context", Command: "kubectl get pods"}, time.Second)
	if r := e.cred(t, "kube", "staging"); !r.OK {
		t.Fatal(r.Error)
	}
	if e.prompts.Load() != 0 {
		t.Fatal("fallback should not be used when a UI is connected")
	}
	g, _ := protocol.Call(e.controlS, protocol.Request{Op: "grants"}, time.Second)
	if len(g.Grants) != 1 || g.Grants[0].Option != "1h" {
		t.Fatalf("grants: %+v", g.Grants)
	}
}

func TestBrokerSocketCannotApprove(t *testing.T) {
	e := start(t)
	for _, op := range []string{"decision", "revoke", "subscribe", "reload", "grants"} {
		r, err := protocol.Call(e.brokerS, protocol.Request{Op: op, All: true, Choice: "1h"}, time.Second)
		if err != nil || r.OK {
			t.Fatalf("op %s must be refused on broker socket: %v %+v", op, err, r)
		}
	}
}

func dialSub(path string) (*protocol.Conn, error) {
	c, err := netDial(path)
	if err != nil {
		return nil, err
	}
	pc := protocol.Wrap(c)
	if err := pc.Send(protocol.Request{Op: "subscribe"}); err != nil {
		return nil, err
	}
	var r protocol.Response
	return pc, pc.Recv(&r)
}

func TestContextMatchesTool(t *testing.T) {
	b := New(config.Default(), "", audit.Open(t.TempDir()+"/a"))
	b.AddContext("kubectl get pods", "", "", "", "")
	b.AddContext("ls -la", "", "", "", "")
	if got, _ := b.contextFor("kube", ""); got != "kubectl get pods" {
		t.Fatalf("kube: %q", got)
	}
	if got, _ := b.contextFor("git", ""); got != "(latest Bash command) ls -la" {
		t.Fatalf("git: %q", got)
	}
	if containsWord("digit", "git") || !containsWord("cd x && git push", "git") {
		t.Fatal("word match")
	}
}

func TestPassthroughOnlyRunsAfterApproval(t *testing.T) {
	e := start(t)
	cfg := e.b.Config()
	cfg.Passthrough.Tools = []string{"kube"}
	var ran atomic.Int32
	old := passthrough.Runner
	t.Cleanup(func() { passthrough.Runner = old })
	passthrough.Runner = func(_ context.Context, _ []string, _ []byte, name string, args ...string) ([]byte, error) {
		ran.Add(1)
		if name == "kubectl" {
			return []byte(`{"users":[{"user":{"exec":{"command":"plugin"}}}]}`), nil
		}
		return []byte(`{"kind":"ExecCredential","status":{"token":"mine","expirationTimestamp":"2099-01-01T00:00:00Z"}}`), nil
	}
	var sawPassthrough atomic.Bool
	e.b.Hub.Fallback = func(_ context.Context, r approval.Request) (string, error) {
		if ran.Load() != 0 {
			t.Error("host credential commands ran before approval")
		}
		sawPassthrough.Store(approval.Event(r).Passthrough)
		return e.answer.Load().(string), nil
	}
	e.answer.Store("deny")
	if r := e.cred(t, "kube", "gke_p_z_c"); r.OK || ran.Load() != 0 {
		t.Fatalf("deny must not touch your credentials: %+v ran=%d", r, ran.Load())
	}
	e.answer.Store("once")
	r := e.cred(t, "kube", "gke_p_z_c")
	if !r.OK || r.Credential.Token != "mine" || !sawPassthrough.Load() {
		t.Fatalf("%+v passthrough=%v", r, sawPassthrough.Load())
	}
	ev := e.auditEvents(t)
	if ev[len(ev)-1] != "issue" {
		t.Fatal(ev)
	}
	last := audit.Open(e.auditP).Tail(1)
	if !strings.Contains(string(last[0]), "your credentials") {
		t.Fatalf("audit detail: %s", last[0])
	}
}

func TestOnceCoversTheWholeCommand(t *testing.T) {
	e := start(t)
	e.answer.Store("once")
	var labels []string
	var recent []int
	e.b.Hub.Fallback = func(_ context.Context, r approval.Request) (string, error) {
		e.prompts.Add(1)
		labels = append(labels, approval.Event(r).Options[0].Display)
		recent = append(recent, r.Recent)
		return e.answer.Load().(string), nil
	}
	// glab mr create: one command, three API calls.
	e.b.AddContext("glab mr create --draft", "", "", "", "toolu_1")
	for i := 0; i < 3; i++ {
		if r := e.cred(t, "kube", "staging"); !r.OK {
			t.Fatal(r.Error)
		}
	}
	if n := e.prompts.Load(); n != 1 {
		t.Fatalf("one command should prompt once, got %d", n)
	}
	if labels[0] != "this command" {
		t.Fatalf("label %q", labels[0])
	}
	// Command finished: the grant is gone, the next command asks again.
	e.b.EndContext("toolu_1")
	e.b.AddContext("glab mr view 518", "", "", "", "toolu_2")
	e.cred(t, "kube", "staging")
	if n := e.prompts.Load(); n != 2 {
		t.Fatalf("new command should prompt, got %d prompts", n)
	}
	if recent[1] != 1 {
		t.Fatalf("second prompt should know about the first approval, got %v", recent)
	}
	// Without hook context, once is a single use again.
	e.b.EndContext("toolu_2")
	e.b.contexts = nil
	e.cred(t, "kube", "staging")
	e.cred(t, "kube", "staging")
	if n := e.prompts.Load(); n != 4 {
		t.Fatalf("no context: once per request, got %d prompts", n)
	}
}

// A reads grant covers later reads without a popup (and reports them as
// auto-allowed) but never a write.
func TestReadsGrant(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	var asked []approval.Request
	e.b.Hub.Fallback = func(_ context.Context, r approval.Request) (string, error) {
		asked = append(asked, r)
		if r.Access == "read" {
			return "reads:15m", nil
		}
		return "deny", nil
	}
	read := ProcInfo{Access: "read", AccessWhy: "GET request"}
	write := ProcInfo{Access: "write", AccessWhy: "POST request"}
	if _, err := e.b.Credential(ctx, "kube", "staging", read); err != nil {
		t.Fatal(err)
	}
	if _, err := e.b.Credential(ctx, "kube", "staging", read); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0].Access != "read" {
		t.Fatalf("want one prompt for the first read, got %d", len(asked))
	}
	if a := e.b.Auto(); len(a) != 1 || !a[0].Reads || a[0].Access != "read" {
		t.Fatalf("auto: %+v", a)
	}
	if _, err := e.b.Credential(ctx, "kube", "staging", write); err == nil {
		t.Fatal("a write must not ride on a reads grant")
	}
	if len(asked) != 2 || asked[1].Access != "write" {
		t.Fatalf("the write should have asked: %d prompts", len(asked))
	}
	// "reads:" is refused for a write request, whatever the UI sends.
	e.b.Hub.Fallback = func(context.Context, approval.Request) (string, error) { return "reads:15m", nil }
	if _, err := e.b.Credential(ctx, "aws", "dev", write); err == nil {
		t.Fatal("reads: on a write must fail closed")
	}
}

// Without a caller-supplied access, the running commands decide; a write
// running next to a read makes it a write.
func TestAccessFromCommands(t *testing.T) {
	e := start(t)
	id := config.Identity{Tool: "kube", Target: "staging"}
	if v := e.b.accessFor(id, ProcInfo{}); v.Access != "write" {
		t.Fatal("no command: write")
	}
	e.b.AddContext("kubectl get pods", "/", "s", "", "t1")
	if v := e.b.accessFor(id, ProcInfo{}); v.Access != "read" {
		t.Fatalf("kubectl get: %+v", v)
	}
	e.b.AddContext("kubectl delete pod x", "/", "s", "", "t2")
	if v := e.b.accessFor(id, ProcInfo{}); v.Access != "write" {
		t.Fatal("concurrent delete must make it a write")
	}
	e.b.EndContext("t2")
	if v := e.b.accessFor(id, ProcInfo{}); v.Access != "read" {
		t.Fatal("after the delete ended: read again")
	}
	if v := e.b.accessFor(config.Identity{Tool: "ssh", Target: "signature:git"}, ProcInfo{}); v.Access != "safe" {
		t.Fatal("signing is a write")
	}
}

// Running outside the sandbox asks every time, once, with Touch ID, and no
// grant (not even a full 15m one) ever covers it.
func TestUnsandboxedAlwaysAsks(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	var asked []approval.Request
	e.b.Hub.Fallback = func(_ context.Context, r approval.Request) (string, error) {
		asked = append(asked, r)
		return r.Options[0].Name, nil
	}
	e.b.Grants.Add(ToolUnsandboxed, "/repo", "", "", "15m", 15*time.Minute, false, false)
	for i := 0; i < 2; i++ {
		if err := e.b.ApproveUnsandboxed(ctx, "npx playwright test", "/repo", ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(asked) != 2 {
		t.Fatalf("want a prompt each time, got %d", len(asked))
	}
	r := asked[0]
	if !r.TouchID || len(r.Options) != 1 || !r.Options[0].Once || r.Access != "write" || r.Command != "npx playwright test" {
		t.Fatalf("request: %+v", r)
	}
	e.b.Hub.Fallback = func(context.Context, approval.Request) (string, error) { return "reads:15m", nil }
	if err := e.b.ApproveUnsandboxed(ctx, "x", "/repo", ""); err == nil {
		t.Fatal("anything but the once option must deny")
	}
}

// Auto mode: reads and safe writes on non-prod go through; unknown targets
// ask once ("is this production?") and remember; git push needs "always"
// per repo; writes and prod always ask.
func TestAutoPolicy(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	var mu sync.Mutex
	var asked []approval.Request
	answerFn := func(r approval.Request) (string, bool, string) { return "deny", false, "" }
	setAnswer := func(f func(approval.Request) (string, bool, string)) { mu.Lock(); answerFn = f; mu.Unlock() }
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(asked) }
	get := func(i int) approval.Request { mu.Lock(); defer mu.Unlock(); return asked[i] }
	// Answer like the app does: choice plus extras through the hub.
	e.b.Hub.Fallback = nil
	sub := e.b.Hub.Subscribe()
	go func() {
		for ev := range sub.Events() {
			if ev.Type != "approval_request" {
				continue
			}
			r := approval.Request{ID: ev.ID, Access: ev.Access, AskEnv: ev.AskEnv, RememberLabel: ev.RememberLabel, Command: ev.Command}
			mu.Lock()
			asked = append(asked, r)
			f := answerFn
			mu.Unlock()
			c, rem, env := f(r)
			e.b.Hub.Decide(ev.ID, c, rem, env)
		}
	}()
	var saved []func(*config.Auto)
	e.b.OnAuto = func(f func(*config.Auto)) { mu.Lock(); saved = append(saved, f); mu.Unlock() }

	kube := ProcInfo{}
	e.b.AddContext("kubectl get pods", "/", "s", "", "t1")
	// "staging" is unknown: ask, offer the env question, answer non-prod.
	setAnswer(func(r approval.Request) (string, bool, string) { return "once", false, "nonprod" })
	if _, err := e.b.Credential(ctx, "kube", "staging", kube); err != nil {
		t.Fatal(err)
	}
	if count() != 1 || !get(0).AskEnv || get(0).Access != "read" {
		t.Fatalf("first: %d", count())
	}
	mu.Lock()
	nsaved := len(saved)
	mu.Unlock()
	if nsaved != 1 {
		t.Fatal("the env answer must be saved")
	}
	// Now non-prod: the next read goes through without asking.
	e.b.EndContext("t1")
	e.b.AddContext("kubectl logs deploy/api", "/", "s", "", "t2")
	if _, err := e.b.Credential(ctx, "kube", "staging", kube); err != nil {
		t.Fatal(err)
	}
	if count() != 1 {
		t.Fatal("a read on non-prod must not ask")
	}
	if a := e.b.Auto(); len(a) == 0 || a[len(a)-1].Grant != "read on non-prod" {
		t.Fatalf("auto: %+v", a)
	}
	// A write on non-prod still asks.
	e.b.EndContext("t2")
	e.b.AddContext("kubectl delete pod x", "/", "s", "", "t3")
	setAnswer(func(r approval.Request) (string, bool, string) { return "deny", false, "" })
	if _, err := e.b.Credential(ctx, "kube", "staging", kube); err == nil {
		t.Fatal("write must ask (and was denied)")
	}
	if count() != 2 || get(1).AskEnv || get(1).RememberLabel != "" {
		t.Fatalf("write: %+v", get(1))
	}
	// Pause: even the read asks again.
	e.b.EndContext("t3")
	e.b.AddContext("kubectl get ns", "/", "s", "", "t4")
	e.b.SetAutoPaused(true)
	if _, err := e.b.Credential(ctx, "kube", "staging", kube); err == nil || count() != 3 {
		t.Fatal("paused: must ask")
	}
	e.b.SetAutoPaused(false)
	e.b.EndContext("t4")

	// git push: safe, but only automatic after "always" for this repo.
	e.b.Reload()
	cfg := e.b.Config()
	cfg.Passthrough.Tools = append(cfg.Passthrough.Tools, "ssh")
	e.b.AddContext("cd /repo && git push origin feature/x", "/", "s", "", "p1")
	setAnswer(func(r approval.Request) (string, bool, string) { return "once", true, "" })
	if err := e.b.ApproveUse(ctx, "ssh", "login:git", "", kube); err != nil {
		t.Fatal(err)
	}
	last := get(count() - 1)
	if last.Access != "safe" || last.RememberLabel != "Always allow git push in repo" {
		t.Fatalf("push: %+v", last)
	}
	n := count()
	e.b.EndContext("p1")
	e.b.AddContext("git -C /repo push -u origin feature/y", "/", "s", "", "p2")
	if err := e.b.ApproveUse(ctx, "ssh", "login:git", "", kube); err != nil {
		t.Fatal(err)
	}
	if count() != n {
		t.Fatal("remembered push must not ask")
	}
	e.b.EndContext("p2")
	e.b.AddContext("cd /other && git push origin feature/z", "/", "s", "", "p3")
	setAnswer(func(r approval.Request) (string, bool, string) { return "deny", false, "" })
	if err := e.b.ApproveUse(ctx, "ssh", "login:git", "", kube); err == nil || count() != n+1 {
		t.Fatal("another repo must ask")
	}
}

func TestProdByName(t *testing.T) {
	e := start(t)
	cfg := e.b.Config()
	for target, want := range map[string]string{
		"digital-pvp-prod": "prod", "gke_x_europe-west4_prd": "prod", "production-db": "prod",
		"shop-live": "prod", "live": "prod", "eu-live-cluster": "prod",
		"staging": "unknown", "delivery-api": "unknown", "products-api": "unknown", "olive": "unknown",
	} {
		if got := e.b.envFor(cfg, config.Identity{Tool: "kube", Target: target}); got != want {
			t.Errorf("%s: %s, want %s", target, got, want)
		}
	}
}
