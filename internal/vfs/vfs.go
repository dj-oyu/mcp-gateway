package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/attention"
	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mailbox"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
	"github.com/dj-oyu/mcp-gateway/internal/registry"
)

const (
	maxPipelineStages = 8
	maxOutputBytes    = 64 * 1024
)

// ToolDescription and Instructions are the only texts every connected agent reads, so they start
// with what the gateway can do for the user. Shared by all MCP entrances.
const (
	ToolDescription = "Notify the user's phone and status board when blocked, failed or done (通知/スマホ): run `/mcp/tools/notify --help`. " +
		"Execute Unix-like discovery and tool invocation commands against the virtual /mcp filesystem (ls, grep, find, cat, head, tail, /mcp/tools/<name>, wait, kill, pipes |)."
	Instructions = "This gateway can notify the user's phone and status board. When work the user asked for is finished, has failed, or needs their decision while they may be away, " +
		"call mcp_exec with `/mcp/tools/notify --help` and follow it. Find other tools with `ls -l /mcp/tools`."
)

// Attention is the built-in notification feature (internal/attention).
type Attention interface {
	NotifyCommand(ctx context.Context, args []string, stdin string) (string, error)
	ListFiles(ctx context.Context) ([]string, error)
	ReadFile(ctx context.Context, name string) (string, error)
}

// Mailbox is the built-in feature for letters between agents (internal/mailbox).
type Mailbox interface {
	Visible(ctx context.Context) bool
	AgentCommand(ctx context.Context, args []string, stdin string) (string, error)
}

type ResourceReader interface {
	ReadResource(ctx context.Context, serverURL, uri string) (string, error)
}

type ExecResult struct {
	Stdout   string
	Stderr   string
	Content  []mcpclient.ContentBlock
	ExitCode int
}

type Executor struct {
	reg     *registry.Registry
	disp    *dispatcher.Dispatcher
	resRead ResourceReader
	attn    Attention // nil when not mounted
	box     Mailbox   // nil when not mounted
}

func New(reg *registry.Registry, disp *dispatcher.Dispatcher, resRead ResourceReader) *Executor {
	return &Executor{
		reg:     reg,
		disp:    disp,
		resRead: resRead,
	}
}

// MountAttention adds /mcp/tools/notify and /mcp/attention. Call it before serving.
func (e *Executor) MountAttention(a Attention) {
	e.attn = a
	e.reg.RegisterBuiltin(registry.ToolDef{Name: "notify", Description: attention.NotifyDescription})
}

const mailboxTool = "agent"

// MountMailbox adds /mcp/tools/agent for the callers that have a mailbox. Call it before serving.
func (e *Executor) MountMailbox(m Mailbox) {
	e.box = m
	e.reg.RegisterBuiltin(registry.ToolDef{Name: mailboxTool, Description: mailbox.AgentDescription})
}

// hidden reports whether the caller must not know about a tool.
func (e *Executor) hidden(ctx context.Context, t registry.ExposedTool) bool {
	return t.Builtin && t.ExposedName == mailboxTool && !e.box.Visible(ctx)
}

func (e *Executor) listTools(ctx context.Context) []registry.ExposedTool {
	return slices.DeleteFunc(e.reg.ListExposedTools(), func(t registry.ExposedTool) bool { return e.hidden(ctx, t) })
}

func (e *Executor) resolveTool(ctx context.Context, name string) (registry.ExposedTool, bool) {
	t, ok := e.reg.ResolveTool(name)
	return t, ok && !e.hidden(ctx, t)
}

// attentionFiles returns the full paths under /mcp/attention.
func (e *Executor) attentionFiles(ctx context.Context) ([]string, error) {
	if e.attn == nil {
		return nil, nil
	}
	names, err := e.attn.ListFiles(ctx)
	for i := range names {
		names[i] = "/mcp/attention/" + names[i]
	}
	return names, err
}

func (e *Executor) Exec(ctx context.Context, sessionID, commandLine, initialStdin string) ExecResult {
	stages, err := parsePipeline(commandLine)
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 2}
	}
	if len(stages) == 0 {
		return ExecResult{Stderr: "empty command", ExitCode: 2}
	}
	if len(stages) > maxPipelineStages {
		return ExecResult{Stderr: fmt.Sprintf("too many pipeline stages (max %d)", maxPipelineStages), ExitCode: 2}
	}

	stdin := initialStdin
	var finalContent []mcpclient.ContentBlock
	for idx, args := range stages {
		res := e.execStage(ctx, sessionID, args, stdin)
		if res.ExitCode != 0 {
			return res
		}
		stdin = res.Stdout
		if len(stages) == 1 && idx == 0 && len(res.Content) > 0 {
			finalContent = res.Content
		}
	}

	out := stdin
	if len(out) > maxOutputBytes {
		out = out[:maxOutputBytes] + "\n... [output truncated at 64 KiB]"
	}
	return ExecResult{Stdout: out, Content: finalContent, ExitCode: 0}
}

func (e *Executor) execStage(ctx context.Context, sessionID string, args []string, stdin string) ExecResult {
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "ls":
		return e.cmdLS(ctx, rest)
	case "cat":
		return e.cmdCat(ctx, rest, stdin)
	case "head":
		return e.cmdHeadTail(ctx, rest, stdin, false)
	case "tail":
		return e.cmdHeadTail(ctx, rest, stdin, true)
	case "grep":
		return e.cmdGrep(ctx, rest, stdin)
	case "find":
		return e.cmdFind(ctx, rest)
	case "wait", "/mcp/jobs/wait":
		return e.cmdWait(ctx, rest)
	case "kill":
		return e.cmdKill(rest)
	default:
		if strings.HasPrefix(cmd, "/mcp/tools/") || strings.HasPrefix(cmd, "/mcp/servers/") {
			return e.cmdTool(ctx, sessionID, cmd, rest, stdin)
		}
		return ExecResult{Stderr: fmt.Sprintf("unsupported command: %s", cmd), ExitCode: 127}
	}
}

func cleanMCPPath(raw string) (string, error) {
	if raw == "" {
		return "/mcp", nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("path must be absolute under /mcp: %s", raw)
	}
	cleaned := path.Clean(raw)
	if cleaned != "/mcp" && !strings.HasPrefix(cleaned, "/mcp/") {
		return "", fmt.Errorf("access denied outside /mcp: %s", raw)
	}
	return cleaned, nil
}

func (e *Executor) cmdLS(ctx context.Context, args []string) ExecResult {
	longFmt := false
	target := "/mcp"
	for _, a := range args {
		if a == "-l" {
			longFmt = true
		} else if strings.HasPrefix(a, "-") {
			return ExecResult{Stderr: "ls: unsupported flag " + a, ExitCode: 2}
		} else {
			target = a
		}
	}
	p, err := cleanMCPPath(target)
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}

	var lines []string
	switch {
	case p == "/mcp":
		lines = []string{"status", "tools/", "servers/", "resources/", "jobs/"}
		if e.attn != nil {
			lines = append(lines, "attention/")
		}
	case p == "/mcp/attention" && e.attn != nil:
		files, err := e.attentionFiles(ctx)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		for _, f := range files {
			lines = append(lines, path.Base(f))
		}
	case p == "/mcp/tools":
		for _, t := range e.listTools(ctx) {
			if longFmt {
				lines = append(lines, fmt.Sprintf("%s\t[%s]\t%s", t.ExposedName, t.Server, t.Tool.Description))
			} else {
				lines = append(lines, t.ExposedName)
			}
		}
	case p == "/mcp/servers":
		for _, s := range e.reg.ListServers() {
			if longFmt {
				lines = append(lines, fmt.Sprintf("%s\t%s\tttl=%ds\ttools=%d", s.Name, s.State, s.TTLRemSec, len(s.Tools)))
			} else {
				lines = append(lines, s.Name)
			}
		}
	case p == "/mcp/resources":
		for _, r := range e.reg.ListExposedResources() {
			if longFmt {
				lines = append(lines, fmt.Sprintf("%s\t[%s]\t%s", r.ExposedPath, r.Server, r.Resource.URI))
			} else {
				lines = append(lines, r.ExposedPath)
			}
		}
	case p == "/mcp/jobs":
		for _, j := range e.disp.ListJobs() {
			if longFmt {
				lines = append(lines, fmt.Sprintf("%s\t%s\t%s:%s", j.ID, j.Status, j.Server, j.ToolName))
			} else {
				lines = append(lines, j.ID)
			}
		}
	case strings.HasPrefix(p, "/mcp/servers/"):
		parts := strings.Split(strings.TrimPrefix(p, "/mcp/servers/"), "/")
		srv, ok := e.reg.GetServer(parts[0])
		if !ok {
			return ExecResult{Stderr: "server not found: " + parts[0], ExitCode: 1}
		}
		if len(parts) == 1 {
			lines = []string{"status", "tools/", "resources/"}
		} else if len(parts) == 2 && parts[1] == "tools" {
			for _, t := range srv.Tools {
				if longFmt {
					lines = append(lines, fmt.Sprintf("%s\t%s", t.Name, t.Description))
				} else {
					lines = append(lines, t.Name)
				}
			}
		} else if len(parts) == 2 && parts[1] == "resources" {
			for _, r := range srv.Resources {
				name := r.Name
				if name == "" {
					name = r.URI
				}
				lines = append(lines, name)
			}
		} else {
			return ExecResult{Stderr: "not a directory: " + p, ExitCode: 1}
		}
	default:
		return ExecResult{Stderr: "no such directory: " + p, ExitCode: 1}
	}

	if len(lines) == 0 {
		return ExecResult{Stdout: "", ExitCode: 0}
	}
	return ExecResult{Stdout: strings.Join(lines, "\n") + "\n", ExitCode: 0}
}

func (e *Executor) readVirtualFile(ctx context.Context, p string) (string, error) {
	switch {
	case p == "/mcp/status":
		raw, _ := json.MarshalIndent(map[string]any{"servers": e.reg.ListServers()}, "", "  ")
		return string(raw) + "\n", nil
	case strings.HasPrefix(p, "/mcp/tools/"):
		name := strings.TrimPrefix(p, "/mcp/tools/")
		t, ok := e.resolveTool(ctx, name)
		if !ok {
			return "", fmt.Errorf("tool not found: %s", p)
		}
		return formatToolHelp(t), nil
	case strings.HasPrefix(p, "/mcp/attention/") && e.attn != nil:
		return e.attn.ReadFile(ctx, strings.TrimPrefix(p, "/mcp/attention/"))
	case strings.HasPrefix(p, "/mcp/jobs/"):
		jobID := strings.TrimPrefix(p, "/mcp/jobs/")
		j, ok := e.disp.GetJob(jobID)
		if !ok {
			return "", fmt.Errorf("job not found: %s", jobID)
		}
		raw, _ := json.MarshalIndent(j, "", "  ")
		return string(raw) + "\n", nil
	case strings.HasPrefix(p, "/mcp/resources/"):
		rel := strings.TrimPrefix(p, "/mcp/resources/")
		for _, r := range e.reg.ListExposedResources() {
			if r.ExposedPath == rel {
				if e.resRead == nil {
					return "", errors.New("resource reader unavailable")
				}
				return e.resRead.ReadResource(registry.WithBackendAuthToken(ctx, r.AuthToken), r.ServerURL, r.Resource.URI)
			}
		}
		return "", fmt.Errorf("resource not found: %s", p)
	case strings.HasPrefix(p, "/mcp/servers/"):
		parts := strings.Split(strings.TrimPrefix(p, "/mcp/servers/"), "/")
		srv, ok := e.reg.GetServer(parts[0])
		if !ok {
			return "", fmt.Errorf("server not found: %s", parts[0])
		}
		if len(parts) == 2 && parts[1] == "status" {
			raw, _ := json.MarshalIndent(srv, "", "  ")
			return string(raw) + "\n", nil
		}
		if len(parts) == 3 && parts[1] == "tools" {
			t, ok := e.reg.ResolveServerTool(parts[0], parts[2])
			if !ok {
				return "", fmt.Errorf("tool not found: %s", p)
			}
			return formatToolHelp(t), nil
		}
		if len(parts) >= 3 && parts[1] == "resources" {
			rel := strings.Join(parts[2:], "/")
			for _, r := range srv.Resources {
				if r.Name == rel || r.URI == rel {
					if e.resRead == nil {
						return "", errors.New("resource reader unavailable")
					}
					return e.resRead.ReadResource(registry.WithBackendAuthToken(ctx, e.reg.GetServerAuthToken(srv.Name)), srv.URL, r.URI)
				}
			}
		}
	}
	return "", fmt.Errorf("no such file: %s", p)
}

func (e *Executor) cmdCat(ctx context.Context, args []string, stdin string) ExecResult {
	if len(args) == 0 {
		return ExecResult{Stdout: stdin, ExitCode: 0}
	}
	var b strings.Builder
	for _, rawPath := range args {
		p, err := cleanMCPPath(rawPath)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		content, err := e.readVirtualFile(ctx, p)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		b.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			b.WriteByte('\n')
		}
	}
	return ExecResult{Stdout: b.String(), ExitCode: 0}
}

func (e *Executor) cmdHeadTail(ctx context.Context, args []string, stdin string, isTail bool) ExecResult {
	n := 10
	var filePath string
	for i := 0; i < len(args); i++ {
		if args[i] == "-n" && i+1 < len(args) {
			parsed, err := strconv.Atoi(args[i+1])
			if err != nil || parsed < 0 {
				return ExecResult{Stderr: "invalid -n count", ExitCode: 2}
			}
			n = parsed
			i++
		} else if !strings.HasPrefix(args[i], "-") {
			filePath = args[i]
		}
	}
	text := stdin
	if filePath != "" {
		p, err := cleanMCPPath(filePath)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		content, err := e.readVirtualFile(ctx, p)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		text = content
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		return ExecResult{Stdout: "", ExitCode: 0}
	}
	if n == 0 {
		return ExecResult{Stdout: "", ExitCode: 0}
	}
	if len(lines) > n {
		if isTail {
			lines = lines[len(lines)-n:]
		} else {
			lines = lines[:n]
		}
	}
	return ExecResult{Stdout: strings.Join(lines, "\n") + "\n", ExitCode: 0}
}

func (e *Executor) cmdGrep(ctx context.Context, args []string, stdin string) ExecResult {
	ignoreCase := false
	recursive := false
	lineNums := false
	var positional []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			for _, ch := range a[1:] {
				switch ch {
				case 'i':
					ignoreCase = true
				case 'r':
					recursive = true
				case 'n':
					lineNums = true
				default:
					return ExecResult{Stderr: fmt.Sprintf("grep: unsupported flag -%c", ch), ExitCode: 2}
				}
			}
		} else {
			positional = append(positional, a)
		}
	}
	if len(positional) == 0 {
		return ExecResult{Stderr: "grep: pattern required", ExitCode: 2}
	}
	pattern := positional[0]
	if ignoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return ExecResult{Stderr: "grep: invalid regex: " + err.Error(), ExitCode: 2}
	}

	var matches []string
	if len(positional) == 1 {
		for idx, line := range strings.Split(strings.TrimSuffix(stdin, "\n"), "\n") {
			if stdin == "" {
				break
			}
			if re.MatchString(line) {
				if lineNums {
					matches = append(matches, fmt.Sprintf("%d:%s", idx+1, line))
				} else {
					matches = append(matches, line)
				}
			}
		}
	} else {
		p, err := cleanMCPPath(positional[1])
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		files, err := e.collectFilesUnder(ctx, p, recursive)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		for _, fp := range files {
			content, err := e.readVirtualFile(ctx, fp)
			if err != nil {
				continue
			}
			for idx, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
				if re.MatchString(line) {
					if lineNums {
						matches = append(matches, fmt.Sprintf("%s:%d:%s", fp, idx+1, line))
					} else {
						matches = append(matches, fmt.Sprintf("%s:%s", fp, line))
					}
				}
			}
		}
	}

	if len(matches) == 0 {
		return ExecResult{Stdout: "", ExitCode: 0}
	}
	return ExecResult{Stdout: strings.Join(matches, "\n") + "\n", ExitCode: 0}
}

func (e *Executor) collectFilesUnder(ctx context.Context, p string, recursive bool) ([]string, error) {
	var files []string
	switch {
	case p == "/mcp/tools" && recursive:
		for _, t := range e.listTools(ctx) {
			files = append(files, "/mcp/tools/"+t.ExposedName)
		}
	case p == "/mcp/resources" && recursive:
		for _, r := range e.reg.ListExposedResources() {
			files = append(files, "/mcp/resources/"+r.ExposedPath)
		}
	case p == "/mcp/jobs" && recursive:
		for _, j := range e.disp.ListJobs() {
			files = append(files, "/mcp/jobs/"+j.ID)
		}
	case p == "/mcp" && recursive:
		files = append(files, "/mcp/status")
		for _, dir := range []string{"/mcp/tools", "/mcp/resources", "/mcp/jobs", "/mcp/attention"} {
			sub, err := e.collectFilesUnder(ctx, dir, true)
			if err != nil {
				return nil, err
			}
			files = append(files, sub...)
		}
	case p == "/mcp/attention" && recursive:
		var err error
		if files, err = e.attentionFiles(ctx); err != nil {
			return nil, err
		}
	default:
		files = append(files, p)
	}
	sort.Strings(files)
	return files, nil
}

func (e *Executor) cmdFind(ctx context.Context, args []string) ExecResult {
	root := "/mcp"
	nameGlob := ""
	typeFilter := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-name":
			if i+1 < len(args) {
				nameGlob = args[i+1]
				i++
			}
		case "-type":
			if i+1 < len(args) {
				typeFilter = args[i+1]
				i++
			}
		default:
			if !strings.HasPrefix(args[i], "-") {
				root = args[i]
			}
		}
	}
	p, err := cleanMCPPath(root)
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}

	type node struct {
		path  string
		isDir bool
	}
	var all []node
	all = append(all,
		node{"/mcp", true},
		node{"/mcp/status", false},
		node{"/mcp/tools", true},
		node{"/mcp/servers", true},
		node{"/mcp/resources", true},
		node{"/mcp/jobs", true},
	)
	for _, t := range e.listTools(ctx) {
		all = append(all, node{"/mcp/tools/" + t.ExposedName, false})
	}
	for _, s := range e.reg.ListServers() {
		all = append(all,
			node{"/mcp/servers/" + s.Name, true},
			node{"/mcp/servers/" + s.Name + "/status", false},
			node{"/mcp/servers/" + s.Name + "/tools", true},
			node{"/mcp/servers/" + s.Name + "/resources", true},
		)
		for _, t := range s.Tools {
			all = append(all, node{"/mcp/servers/" + s.Name + "/tools/" + t.Name, false})
		}
	}
	for _, r := range e.reg.ListExposedResources() {
		all = append(all, node{"/mcp/resources/" + r.ExposedPath, false})
	}
	for _, j := range e.disp.ListJobs() {
		all = append(all, node{"/mcp/jobs/" + j.ID, false})
	}
	if e.attn != nil {
		files, err := e.attentionFiles(ctx)
		if err != nil {
			return ExecResult{Stderr: err.Error(), ExitCode: 1}
		}
		all = append(all, node{"/mcp/attention", true})
		for _, f := range files {
			all = append(all, node{f, false})
		}
	}

	var out []string
	for _, n := range all {
		if n.path != p && !strings.HasPrefix(n.path, p+"/") {
			continue
		}
		if typeFilter == "f" && n.isDir {
			continue
		}
		if typeFilter == "d" && !n.isDir {
			continue
		}
		if nameGlob != "" {
			matched, _ := path.Match(nameGlob, path.Base(n.path))
			if !matched {
				continue
			}
		}
		out = append(out, n.path)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return ExecResult{Stdout: "", ExitCode: 0}
	}
	return ExecResult{Stdout: strings.Join(out, "\n") + "\n", ExitCode: 0}
}

func (e *Executor) cmdTool(ctx context.Context, sessionID, rawPath string, args []string, stdin string) ExecResult {
	p, err := cleanMCPPath(rawPath)
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}
	var resolved registry.ExposedTool
	var ok bool
	if strings.HasPrefix(p, "/mcp/tools/") {
		resolved, ok = e.resolveTool(ctx, strings.TrimPrefix(p, "/mcp/tools/"))
	} else if strings.HasPrefix(p, "/mcp/servers/") {
		parts := strings.Split(strings.TrimPrefix(p, "/mcp/servers/"), "/")
		if len(parts) == 3 && parts[1] == "tools" {
			resolved, ok = e.reg.ResolveServerTool(parts[0], parts[2])
		}
	}
	if !ok {
		return ExecResult{Stderr: "tool not found: " + p, ExitCode: 127}
	}

	if resolved.Builtin {
		return e.cmdBuiltin(ctx, resolved, args, stdin)
	}

	toolArgs := make(map[string]any)
	asyncMode := false
	workspace := ""

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--help", "-h":
			return ExecResult{Stdout: formatToolHelp(resolved), ExitCode: 0}
		case "--async":
			asyncMode = true
		case "--stdin":
			toolArgs["stdin"] = stdin
		case "--workspace":
			if i+1 >= len(args) {
				return ExecResult{Stderr: "--workspace requires a value", ExitCode: 2}
			}
			workspace = args[i+1]
			i++
		case "--json":
			if i+1 >= len(args) {
				return ExecResult{Stderr: "--json requires a JSON object", ExitCode: 2}
			}
			if err := json.Unmarshal([]byte(args[i+1]), &toolArgs); err != nil {
				return ExecResult{Stderr: "invalid --json: " + err.Error(), ExitCode: 2}
			}
			i++
		default:
			if strings.HasPrefix(args[i], "--") && i+1 < len(args) {
				key := strings.TrimPrefix(args[i], "--")
				toolArgs[key] = args[i+1]
				i++
			} else {
				return ExecResult{Stderr: "unexpected argument: " + args[i], ExitCode: 2}
			}
		}
	}
	if workspace == "" {
		if ws, ok := toolArgs["workspace"].(string); ok {
			workspace = ws
		} else if proj, ok := toolArgs["project"].(string); ok {
			workspace = proj
		}
	}

	req := dispatcher.CallRequest{
		Server:    resolved.Server,
		ServerURL: resolved.ServerURL,
		AuthToken: resolved.AuthToken,
		ToolName:  resolved.Tool.Name,
		Arguments: toolArgs,
		Workspace: workspace,
	}

	if asyncMode {
		snap := e.disp.SubmitAsync(sessionID, req)
		raw, _ := json.Marshal(snap)
		return ExecResult{Stdout: string(raw) + "\n", ExitCode: 0}
	}

	res, err := e.disp.RunSync(ctx, req)
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}
	if res.IsError {
		return ExecResult{Stderr: res.Text, ExitCode: 1}
	}
	out := res.Text
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	var richContent []mcpclient.ContentBlock
	for _, blk := range res.Content {
		if blk.Type != "text" {
			richContent = res.Content
			break
		}
	}
	return ExecResult{Stdout: out, Content: richContent, ExitCode: 0}
}

// cmdBuiltin runs a tool of the gateway itself. Without arguments it explains itself.
func (e *Executor) cmdBuiltin(ctx context.Context, tool registry.ExposedTool, args []string, stdin string) ExecResult {
	help := len(args) == 0 || args[0] == "--help" || args[0] == "-h"
	run := func() (string, error) { return e.attn.NotifyCommand(ctx, args, stdin) }
	if tool.ExposedName == mailboxTool {
		// The operation comes first here, so the help flag may follow it.
		help = help || slices.Contains([]string{"--help", "-h"}, args[len(args)-1])
		run = func() (string, error) { return e.box.AgentCommand(ctx, args, stdin) }
	}
	if help {
		return ExecResult{Stdout: formatToolHelp(tool), ExitCode: 0}
	}
	out, err := run()
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}
	return ExecResult{Stdout: out, ExitCode: 0}
}

func (e *Executor) cmdWait(ctx context.Context, args []string) ExecResult {
	if len(args) == 0 {
		return ExecResult{Stderr: "usage: wait <job_id> [--timeout 30s]", ExitCode: 2}
	}
	jobID := args[0]
	timeout := 30 * time.Second
	for i := 1; i < len(args); i++ {
		if args[i] == "--timeout" && i+1 < len(args) {
			d, err := time.ParseDuration(args[i+1])
			if err != nil {
				return ExecResult{Stderr: "invalid --timeout: " + err.Error(), ExitCode: 2}
			}
			timeout = d
			i++
		}
	}
	snap, _, err := e.disp.Wait(ctx, jobID, timeout)
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}
	raw, _ := json.MarshalIndent(snap, "", "  ")
	return ExecResult{Stdout: string(raw) + "\n", ExitCode: 0}
}

func (e *Executor) cmdKill(args []string) ExecResult {
	if len(args) == 0 {
		return ExecResult{Stderr: "usage: kill <job_id>", ExitCode: 2}
	}
	snap, err := e.disp.Kill(args[0])
	if err != nil {
		return ExecResult{Stderr: err.Error(), ExitCode: 1}
	}
	raw, _ := json.MarshalIndent(snap, "", "  ")
	return ExecResult{Stdout: string(raw) + "\n", ExitCode: 0}
}

func formatToolHelp(t registry.ExposedTool) string {
	if t.Builtin {
		if t.ExposedName == mailboxTool {
			return mailbox.AgentHelp
		}
		return attention.NotifyHelp
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Tool: %s (server: %s, remote: %s)\n", t.ExposedName, t.Server, t.Tool.Name)
	if t.Tool.Description != "" {
		fmt.Fprintf(&b, "Description: %s\n", t.Tool.Description)
	}
	if len(t.Tool.InputSchema) > 0 {
		fmt.Fprintf(&b, "InputSchema: %s\n", string(t.Tool.InputSchema))
	}
	return b.String()
}

// parsePipeline tokenizes a minimal Unix pipeline (quotes + '|') and rejects forbidden shell constructs.
func parsePipeline(input string) ([][]string, error) {
	var stages [][]string
	var curStage []string
	var curTok strings.Builder
	inToken := false
	var quote rune

	flushToken := func() {
		if inToken {
			curStage = append(curStage, curTok.String())
			curTok.Reset()
			inToken = false
		}
	}

	runes := []rune(input)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(runes) {
				i++
				curTok.WriteRune(runes[i])
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			curTok.WriteRune(ch)
			continue
		}

		switch ch {
		case '\'', '"':
			quote = ch
			inToken = true
		case ' ', '\t', '\n', '\r':
			flushToken()
		case '|':
			if i+1 < len(runes) && runes[i+1] == '|' {
				return nil, errors.New("forbidden shell operator: ||")
			}
			flushToken()
			if len(curStage) == 0 {
				return nil, errors.New("empty pipeline stage")
			}
			stages = append(stages, curStage)
			curStage = nil
		case ';', '&', '>', '<', '`':
			return nil, fmt.Errorf("forbidden shell syntax: %c", ch)
		case '$':
			if i+1 < len(runes) && runes[i+1] == '(' {
				return nil, errors.New("forbidden command substitution: $(")
			}
			curTok.WriteRune(ch)
			inToken = true
		default:
			curTok.WriteRune(ch)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	flushToken()
	if len(curStage) > 0 {
		stages = append(stages, curStage)
	}
	return stages, nil
}
