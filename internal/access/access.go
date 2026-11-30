// Package access decides whether a credential use is a read. Reads can be
// allowed in bulk ("reads on gitlab.com for 1 h"); everything else asks.
//
// HTTP is decided per request by its method, so a reads grant never lets a
// POST through. Tokens and signatures (kube, gcloud, aws, git, docker, SSH)
// are decided from the command Claude runs: a read only if every program in
// it is a known read or a harmless filter. Anything iris can't see into
// (scripts, interpreters, variables as commands) counts as a write.
package access

import (
	"path"
	"regexp"
	"strings"

	"github.com/mechanomythia/iris/internal/shellfmt"
)

const (
	Read  = "read"
	Write = "write"
)

// HTTPMethod: GET, HEAD and OPTIONS are reads.
func HTTPMethod(method string) (string, string) {
	switch strings.ToUpper(method) {
	case "GET", "HEAD", "OPTIONS":
		return Read, strings.ToUpper(method) + " request"
	}
	return Write, strings.ToUpper(method) + " request"
}

// programs: the commands that use each tool's credential.
var programs = map[string][]string{
	"kube":   {"kubectl", "helm"},
	"aws":    {"aws", "terraform", "tofu"},
	"gcp":    {"gcloud", "gsutil", "bq", "terraform", "tofu"},
	"git":    {"git"},
	"docker": {"docker", "podman"},
	"ssh":    {"git", "ssh", "scp", "rsync", "sftp"},
}

// harmless: programs that can't run another program or use a credential.
var harmless = set("cd", "ls", "pwd", "echo", "printf", "cat", "head", "tail", "grep", "egrep", "fgrep", "rg",
	"jq", "yq", "sort", "uniq", "wc", "cut", "awk", "sed", "tr", "column", "tee", "less", "more", "true", "false",
	"sleep", "date", "base64", "diff", "test", "[", "[[", "basename", "dirname", "realpath", "export", "nl", "fold",
	"fmt", "paste", "rev", "comm", "join", "md5", "shasum", "sha256sum", "stat", "file", "which", "type")

// wrappers run the next word as the command; shellfmt marks it too.
var wrappers = set("sudo", "env", "time", "nohup", "command", "xargs", "exec")

// Safe: additive and reversible (open an MR, comment, push a feature branch,
// sign a commit). Between Read and Write.
const Safe = "safe"

// rank orders levels: the strictest part of a command line decides.
func rank(l string) int {
	switch l {
	case Read:
		return 0
	case Safe:
		return 1
	}
	return 2
}

// Verdict is how iris judged a use.
type Verdict struct {
	Level string // read | safe | write
	Why   string // what decided it, for the card ("git push to feature/x")
	// Action names what is done, for remembered rules ("git push").
	Action string
	// Remember: allowed automatically only after the user said "always"
	// for this repo (git push: it can trigger CI or a deploy).
	Remember bool
	// Dir: the folder the deciding command ran in (after cd / git -C).
	Dir string
}

// CurrentBranch resolves the branch a plain `git push` pushes; set by the
// daemon (it runs git on the host). Nil or "" = unknown, which is a write.
var CurrentBranch func(dir string) string

// Command classifies a command line for one tool (see Classify).
func Command(tool, cmd string) (level, why string) {
	v := Classify(tool, "", "", cmd)
	return v.Level, v.Why
}

// Classify judges a command line for one credential use. The line is split
// into its simple commands; only those that can use this credential count
// (a local `git cherry-pick` can't trigger an SSH login), the strictest of
// them decides, and anything iris can't see into is a write.
func Classify(tool, target, cwd, cmd string) Verdict {
	if tool == "ssh" && strings.HasPrefix(target, "signature:") {
		return Verdict{Level: Safe, Why: "signs a commit or tag (local)", Action: "sign"}
	}
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return Verdict{Level: Write, Why: "no command reported"}
	}
	progs := set(programs[tool]...)
	if len(progs) == 0 {
		return Verdict{Level: Write, Why: "not a tool with reads"}
	}
	dir := cwd
	var parts []Verdict
	for _, words := range shellfmt.Commands(cmd) {
		prog, args, ok := program(words)
		if !ok {
			return Verdict{Level: Write, Why: "runs " + firstText(words) + ", which iris can't see into"}
		}
		if prog == "" {
			continue // assignments, loop headers
		}
		base := path.Base(prog)
		switch {
		case base == "cd":
			if len(args) > 0 {
				dir = join(dir, args[0])
			}
		case progs[base]:
			v, relevant := classifyFor(tool, target, base, args, dir)
			if !relevant {
				continue
			}
			parts = append(parts, v)
		case harmless[base]:
		case otherTool(base):
			// gated by its own tool's prompts
		default:
			return Verdict{Level: Write, Why: "runs " + base + ", which iris can't see into"}
		}
	}
	if len(parts) == 0 {
		return Verdict{Level: Write, Why: "the command doesn't run " + strings.Join(programs[tool], "/")}
	}
	out := Verdict{Level: Read}
	var whys, actions []string
	for _, v := range parts {
		if rank(v.Level) > rank(out.Level) {
			out.Level = v.Level
		}
		out.Remember = out.Remember || v.Remember
		if out.Dir == "" || v.Remember {
			out.Dir = v.Dir
		}
	}
	for _, v := range parts {
		if v.Level == out.Level {
			whys = append(whys, v.Why)
			actions = append(actions, v.Action)
		}
	}
	out.Why = strings.Join(dedupe(whys), ", ")
	out.Action = strings.Join(dedupe(actions), ", ")
	return out
}

func join(dir, p string) string {
	switch {
	case strings.HasPrefix(p, "/"):
		return path.Clean(p)
	case strings.HasPrefix(p, "~"), strings.HasPrefix(p, "$"), dir == "":
		return "" // unknown
	}
	return path.Join(dir, p)
}

// gitRemote: git subcommands that talk to a remote (and so can use an SSH
// login or a git credential). Everything else is local.
var gitRemote = set("fetch", "pull", "push", "clone", "ls-remote", "remote", "submodule")

// classifyFor judges one program for this credential; relevant=false when
// it can't use it at all.
func classifyFor(tool, target, prog string, args []string, dir string) (Verdict, bool) {
	if prog == "git" && (tool == "ssh" || tool == "git") {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-C" {
				dir = join(dir, args[i+1])
			}
		}
		p := positional(args, gitValueFlags)
		if len(p) == 0 || !gitRemote[p[0]] {
			return Verdict{}, false // local: never touches the credential
		}
		if p[0] == "push" {
			return gitPush(args, dir), true
		}
		if p[0] == "remote" && len(p) > 1 && !set("update", "show", "-v", "get-url")[p[1]] {
			return Verdict{Level: Write, Why: "git remote " + p[1], Dir: dir}, true
		}
		return Verdict{Level: Read, Why: "git " + p[0], Action: "git " + p[0], Dir: dir}, true
	}
	lvl, what := classify(tool, prog, args)
	return Verdict{Level: lvl, Why: what, Action: what, Dir: dir}, true
}

// protectedBranch: pushes here can release or deploy; always a write.
func protectedBranch(b string) bool {
	b = strings.TrimPrefix(b, "refs/heads/")
	switch b {
	case "main", "master", "trunk", "develop", "production", "prod", "staging", "live", "gh-pages":
		return true
	}
	return strings.HasPrefix(b, "release") || strings.HasPrefix(b, "hotfix")
}

// gitPush: a push to a feature branch is a safe write that needs a
// remembered "always" per repo; force, delete, tags and protected
// branches are writes.
func gitPush(args []string, dir string) Verdict {
	w := func(why string) Verdict { return Verdict{Level: Write, Why: why, Dir: dir} }
	for _, a := range args {
		switch {
		case a == "-f", a == "--force", strings.HasPrefix(a, "--force-with-lease"), a == "--force-if-includes",
			a == "-d", a == "--delete", a == "--mirror", a == "--all", a == "--tags", a == "--prune":
			return w("git push " + a)
		case strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "f"):
			return w("git push " + a + " (force)")
		}
	}
	p := positional(args, set("-C", "-c", "--git-dir", "--work-tree", "--repo", "-o", "--push-option", "--receive-pack", "--exec"))
	// p[0] = "push", p[1] = remote, p[2:] = refspecs
	var refs []string
	if len(p) > 2 {
		refs = p[2:]
	}
	if len(refs) == 0 || (len(refs) == 1 && refs[0] == "HEAD") {
		b := ""
		if CurrentBranch != nil {
			b = CurrentBranch(dir)
		}
		if b == "" || b == "HEAD" {
			return w("git push of the current branch (unknown)")
		}
		refs = []string{b}
	}
	for _, r := range refs {
		if strings.HasPrefix(r, "+") || strings.HasPrefix(r, ":") || strings.HasPrefix(r, "refs/tags/") {
			return w("git push " + r)
		}
		dst := r
		if i := strings.LastIndex(r, ":"); i >= 0 {
			dst = r[i+1:]
		}
		if protectedBranch(dst) {
			return w("git push to " + dst)
		}
	}
	return Verdict{Level: Safe, Why: "git push to " + strings.Join(refs, ", "), Action: "git push", Remember: true, Dir: dir}
}

// HTTPRequest judges an API request: reads by method; a few additive
// GitLab/GitHub writes (open an MR/PR, comment, create a branch) are safe.
func HTTPRequest(method, urlPath string) Verdict {
	m := strings.ToUpper(method)
	if lvl, why := HTTPMethod(m); lvl == Read {
		return Verdict{Level: Read, Why: why, Action: m}
	}
	if m == "POST" {
		for _, s := range safeHTTP {
			if s.re.MatchString(urlPath) {
				return Verdict{Level: Safe, Why: s.what, Action: s.what}
			}
		}
	}
	return Verdict{Level: Write, Why: m + " " + urlPath, Action: m}
}

type safeEndpoint struct {
	re   *regexp.Regexp
	what string
}

var safeHTTP = []safeEndpoint{
	{regexp.MustCompile(`^/api/v4/projects/[^?]+/merge_requests$`), "opens a merge request"},
	{regexp.MustCompile(`^/api/v4/projects/[^?]+/(merge_requests|issues)/\d+/(notes|discussions)$`), "comments"},
	{regexp.MustCompile(`^/api/v4/projects/[^?]+/merge_requests/\d+/discussions/[^/]+/notes$`), "comments"},
	{regexp.MustCompile(`^/api/v4/projects/[^?]+/repository/branches$`), "creates a branch"},
	{regexp.MustCompile(`^/repos/[^/]+/[^/]+/pulls$`), "opens a pull request"},
	{regexp.MustCompile(`^/repos/[^/]+/[^/]+/(issues|pulls)/\d+/comments$`), "comments"},
}

func otherTool(p string) bool {
	for _, ps := range programs {
		for _, x := range ps {
			if x == p {
				return true
			}
		}
	}
	return p == "glab" || p == "gh" || p == "curl" || p == "wget" // http: decided per request
}

// program returns the command a simple command runs (after wrappers and
// assignments) and its arguments. ok=false when the command position holds
// something iris can't resolve ($VAR, a quoted string).
func program(words []shellfmt.Word) (string, []string, bool) {
	i := 0
	for i < len(words) {
		w := words[i]
		switch {
		case w.Kind == shellfmt.Keyword:
			i++
			if w.Text == "for" || w.Text == "case" {
				return "", nil, true // header: the rest is data
			}
			continue
		case w.Kind == shellfmt.Var && isAssignment(w.Text):
			i++
			continue
		case w.Kind == shellfmt.Cmd:
			if wrappers[w.Text] {
				i++
				for i < len(words) && words[i].Kind == shellfmt.Flag {
					i++
				}
				if w.Text == "env" {
					for i < len(words) && isAssignment(words[i].Text) {
						i++
					}
				}
				if i >= len(words) {
					return w.Text, nil, true
				}
				continue
			}
			return w.Text, texts(words[i+1:]), true
		case w.Kind == shellfmt.Arg && i > 0 && words[i-1].Kind == shellfmt.Keyword:
			return "", nil, true // "in a b c" of a for loop
		default:
			return "", nil, false
		}
	}
	return "", nil, true
}

func isAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	for _, c := range w[:eq] {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func texts(ws []shellfmt.Word) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = unquote(w.Text)
	}
	return out
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
		return s[1 : len(s)-1]
	}
	return s
}

func firstText(ws []shellfmt.Word) string {
	if len(ws) == 0 {
		return "?"
	}
	return ws[0].Text
}

func set(xs ...string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// positional drops flags (and the values of flags that take one).
func positional(args []string, valueFlags map[string]bool) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && valueFlags[a] {
				i++
			}
			continue
		}
		out = append(out, a)
	}
	return out
}

var kubeValueFlags = set("-n", "--namespace", "--context", "--cluster", "--user", "-l", "--selector", "-o", "--output",
	"--kubeconfig", "-c", "--container", "-s", "--server", "--as", "--as-group", "--field-selector", "--sort-by",
	"--since", "--tail", "--template", "-f", "--filename", "-L", "--label-columns", "--request-timeout")

var awsValueFlags = set("--profile", "--region", "--output", "--query", "--endpoint-url", "--cli-read-timeout",
	"--cli-connect-timeout", "--color", "--ca-bundle")

var gitValueFlags = set("-C", "-c", "--git-dir", "--work-tree", "--namespace")

func classify(tool, prog string, args []string) (string, string) {
	switch prog {
	case "kubectl":
		return kubectl(args)
	case "helm":
		p := positional(args, kubeValueFlags)
		if len(p) > 0 && set("list", "ls", "status", "get", "history", "show", "search", "template", "version", "env", "lint")[p[0]] {
			return Read, "helm " + p[0]
		}
		return Write, "helm " + first(p)
	case "gcloud":
		return gcloud(args)
	case "gsutil":
		p := positional(args, nil)
		if len(p) > 0 && set("ls", "cat", "du", "stat", "hash", "version")[p[0]] {
			return Read, "gsutil " + p[0]
		}
		return Write, "gsutil " + first(p)
	case "bq":
		p := positional(args, nil)
		if len(p) > 0 && set("ls", "show", "head", "version")[p[0]] {
			return Read, "bq " + p[0]
		}
		return Write, "bq " + first(p)
	case "aws":
		return awsCLI(args)
	case "terraform", "tofu":
		p := positional(args, nil)
		if len(p) > 0 && (set("plan", "validate", "show", "version", "providers", "fmt")[p[0]] ||
			p[0] == "state" && len(p) > 1 && (p[1] == "list" || p[1] == "show")) {
			return Read, prog + " " + strings.Join(p[:min(2, len(p))], " ")
		}
		return Write, prog + " " + first(p)
	case "git":
		p := positional(args, gitValueFlags)
		if len(p) > 0 && set("fetch", "pull", "clone", "ls-remote", "log", "status", "diff", "show", "remote", "rev-parse", "branch", "describe", "blame")[p[0]] {
			return Read, "git " + p[0]
		}
		return Write, "git " + first(p)
	case "docker", "podman":
		p := positional(args, set("-H", "--host", "--context", "--config"))
		if len(p) > 0 && set("pull", "images", "inspect", "ps", "logs", "history", "search", "version", "info", "manifest", "image")[p[0]] {
			if p[0] == "image" || p[0] == "manifest" {
				if len(p) < 2 || !set("ls", "list", "inspect", "pull", "history")[p[1]] {
					return Write, prog + " " + strings.Join(p[:min(2, len(p))], " ")
				}
			}
			return Read, prog + " " + p[0]
		}
		return Write, prog + " " + first(p)
	case "ssh", "scp", "rsync", "sftp":
		return Write, prog + " (runs or copies on the remote)"
	}
	return Write, prog
}

func first(p []string) string {
	if len(p) == 0 {
		return ""
	}
	return p[0]
}

func kubectl(args []string) (string, string) {
	p := positional(args, kubeValueFlags)
	if len(p) == 0 {
		return Write, "kubectl"
	}
	verb := p[0]
	what := "kubectl " + verb
	switch verb {
	case "get", "describe":
		// Reading secrets hands out their values: never a bulk read.
		for _, r := range p[1:] {
			r = strings.ToLower(r)
			if strings.HasPrefix(r, "secret") || strings.Contains(r, "/secret") || strings.HasPrefix(r, "secrets/") {
				return Write, what + " secret (reveals values)"
			}
			if r == "all" {
				break
			}
		}
		return Read, what
	case "logs", "top", "explain", "api-resources", "api-versions", "version", "cluster-info", "events":
		return Read, what
	case "config":
		if len(p) > 1 && set("view", "get-contexts", "current-context", "get-clusters", "get-users")[p[1]] {
			return Read, what + " " + p[1]
		}
	case "auth":
		if len(p) > 1 && (p[1] == "can-i" || p[1] == "whoami") {
			return Read, what + " " + p[1]
		}
	case "rollout":
		if len(p) > 1 && (p[1] == "status" || p[1] == "history") {
			return Read, what + " " + p[1]
		}
	}
	return Write, what
}

var gcloudWrite = set("create", "delete", "update", "deploy", "set", "add-iam-policy-binding", "remove-iam-policy-binding",
	"set-iam-policy", "patch", "ssh", "scp", "start", "stop", "reset", "import", "export", "run", "submit", "cp", "rm",
	"mv", "rsync", "access", "print-access-token", "print-identity-token", "login", "activate-service-account",
	"get-credentials", "enable", "disable", "add", "remove", "restore", "resize", "execute", "call", "publish", "rollback")

var gcloudRead = set("list", "describe", "get-iam-policy", "read", "get-value", "tail", "info", "version", "get", "ls")

func gcloud(args []string) (string, string) {
	p := positional(args, set("--project", "--format", "--region", "--zone", "--filter", "--limit", "--location",
		"--account", "--configuration", "--sort-by", "--page-size", "--impersonate-service-account", "--freshness"))
	read := ""
	for _, w := range p {
		if gcloudWrite[w] {
			return Write, "gcloud … " + w
		}
		if gcloudRead[w] && read == "" {
			read = w
		}
	}
	if read != "" {
		return Read, "gcloud … " + read
	}
	return Write, "gcloud " + strings.Join(p[:min(2, len(p))], " ")
}

var awsSecretOps = set("get-secret-value", "get-parameter", "get-parameters", "get-parameters-by-path",
	"get-login-password", "get-session-token", "get-federation-token", "get-authorization-token", "get-role-credentials",
	"get-credentials-for-identity", "get-cluster-credentials", "get-temporary-credentials", "get-object")

func awsCLI(args []string) (string, string) {
	p := positional(args, awsValueFlags)
	if len(p) < 2 {
		return Write, "aws " + strings.Join(p, " ")
	}
	svc, op := p[0], p[1]
	what := "aws " + svc + " " + op
	if svc == "s3" {
		if op == "ls" {
			return Read, what
		}
		return Write, what
	}
	if awsSecretOps[op] {
		return Write, what + " (returns secrets)"
	}
	for _, pre := range []string{"describe-", "list-", "get-", "head-", "lookup-", "batch-get-", "search-"} {
		if strings.HasPrefix(op, pre) {
			return Read, what
		}
	}
	return Write, what
}
