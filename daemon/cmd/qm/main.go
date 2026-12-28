// qm shows and controls the local Quiltmesh daemon from a terminal. It talks
// only to the loopback daemon API and writes no chat transcripts.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"unicode"
)

const usage = `qm shows and controls Quiltmesh on this computer.

Usage: qm <command> [--json] [--state-dir DIR] [options]

  status               mode, sharing, disk and downloads
  capacity             how ready the shared models are
  doctor               look for common problems
  models [list]        models you can use
  models search TEXT   find models by name, family or tag
  models show ID       one model in detail
  downloads            downloads in progress and models on this computer
  chat MODEL [TEXT]    Local or Shared chat; reads stdin when TEXT is absent
  embed MODEL [TEXT]   embeddings; reads stdin when TEXT is absent
  requests list|show|submit|vote|report
                       metadata-only model requests board
  share status|on|off  sharing mode and native approval
  settings show|set    sharing settings; set can only lower or disable
  cache list|remove    donor-managed model pieces
  ops node status|health, ops capacity, ops trust verify, ops config validate
                       read-only operator checks from an explicit 0600 config
  version              the running daemon's version

--json prints one object {"v":1,"command":"...","data":{...}}; chat streaming
prints newline-delimited JSON events instead.
Exit codes: 0 ok, 1 failed, 2 wrong usage or settings, 3 Quiltmesh isn't
running, 4 approval required or denied, 5 no route or capacity.
`

// jsonVersion changes when a field of the --json output is removed or changes
// its meaning.
const jsonVersion = 1

// result is what a command found: data for --json and text for people.
type result struct {
	data any
	text func(w io.Writer)
}

// streamedResult is returned by commands that wrote their own stdout.
var streamedResult = &result{}

type invocation struct {
	ctx      context.Context
	c        *client
	args     []string
	stdout   io.Writer
	stderr   io.Writer
	stdin    io.Reader
	asJSON   bool
	stateDir string
	code     int // non-zero operation failure that still prints a result
}

type command struct {
	name   string
	arity  int // exact extra words; -1 when the command parses its own flags/args
	doctor bool
	run    func(inv *invocation) (*result, error)
}

func fixed(fn func(context.Context, *client, []string) (*result, error), arity int) func(*invocation) (*result, error) {
	return func(inv *invocation) (*result, error) { return fn(inv.ctx, inv.c, inv.args) }
}

var commands = []command{
	{name: "status", arity: 0, run: fixed(runStatus, 0)},
	{name: "capacity", arity: 0, run: fixed(runCapacity, 0)},
	{name: "models", arity: 0, run: fixed(runModels, 0)},
	{name: "models list", arity: 0, run: fixed(runModels, 0)},
	{name: "models search", arity: 1, run: fixed(runModelsSearch, 0)},
	{name: "models show", arity: 1, run: fixed(runModelShow, 0)},
	{name: "downloads", arity: 0, run: fixed(runDownloads, 0)},
	{name: "settings show", arity: 0, run: fixed(runSettings, 0)},
	{name: "cache list", arity: 0, run: fixed(runCache, 0)},
	{name: "version", arity: 0, run: fixed(runVersion, 0)},
	{name: "doctor", arity: 0, doctor: true},
	{name: "chat", arity: -1, run: runChat},
	{name: "embed", arity: -1, run: runEmbed},
	{name: "requests list", arity: -1, run: runRequestsList},
	{name: "requests show", arity: 1, run: runRequestShow},
	{name: "requests submit", arity: -1, run: runRequestSubmit},
	{name: "requests vote", arity: 1, run: runRequestVote},
	{name: "requests report", arity: -1, run: runRequestReport},
	{name: "share status", arity: 0, run: runShareStatus},
	{name: "share on", arity: -1, run: runShareOn},
	{name: "share off", arity: 0, run: runShareOff},
	{name: "settings set", arity: -1, run: runSettingsSet},
	{name: "cache remove", arity: 1, run: runCacheRemove},
	{name: "ops node status", arity: -1, run: runOpsNodeStatus},
	{name: "ops node health", arity: -1, run: runOpsNodeHealth},
	{name: "ops capacity", arity: -1, run: runOpsCapacity},
	{name: "ops trust verify", arity: -1, run: runOpsTrustVerify},
	{name: "ops config validate", arity: -1, run: runOpsConfigValidate},
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// parseGlobal pulls the global flags out wherever they appear, leaving the
// command words and any command flags in order.
func parseGlobal(argv []string) (words []string, asJSON bool, stateDir string, err error) {
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--json" || a == "-json":
			asJSON = true
		case a == "--state-dir" || a == "-state-dir":
			if i+1 >= len(argv) {
				return nil, false, "", errors.New("flag needs an argument: -state-dir")
			}
			i++
			stateDir = argv[i]
		case strings.HasPrefix(a, "--state-dir="):
			stateDir = strings.TrimPrefix(a, "--state-dir=")
		case strings.HasPrefix(a, "-state-dir="):
			stateDir = strings.TrimPrefix(a, "-state-dir=")
		default:
			words = append(words, a)
		}
	}
	return words, asJSON, stateDir, nil
}

func run(ctx context.Context, argv []string, stdout, stderr io.Writer) int {
	words, asJSON, stateDir, err := parseGlobal(argv)
	if err != nil {
		fmt.Fprintf(stderr, "qm: %v\n", err)
		return exitUsage
	}
	if len(words) == 0 || words[0] == "help" || words[0] == "--help" || words[0] == "-h" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, args := findCommand(words)
	if cmd == nil {
		fmt.Fprintf(stderr, "qm: unknown command or wrong arguments: %s\nRun \"qm help\" for the commands.\n", printable(strings.Join(words, " ")))
		return exitUsage
	}
	if cmd.arity >= 0 && len(args) != cmd.arity {
		fmt.Fprintf(stderr, "qm: %s: wrong number of arguments\n", cmd.name)
		return exitUsage
	}
	if stateDir == "" {
		if stateDir, err = defaultStateDir(); err != nil {
			fmt.Fprintf(stderr, "qm: %s\n", printable(err.Error()))
			return exitCode(err)
		}
	}
	code := 0
	inv := &invocation{
		ctx: ctx, args: args, stdout: stdout, stderr: stderr, stdin: stdinReader,
		asJSON: asJSON, stateDir: stateDir,
	}
	var res *result
	if cmd.doctor {
		res, code = runDoctor(ctx, stateDir)
	} else {
		c, cerr := connect(stateDir)
		if cerr != nil {
			err = cerr
		} else {
			inv.c = c
			res, err = cmd.run(inv)
			if inv.code != 0 {
				code = inv.code
			}
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "qm: %s\n", printable(err.Error()))
		return exitCode(err)
	}
	if res == nil || res == streamedResult {
		return code
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(map[string]any{"v": jsonVersion, "command": cmd.name, "data": res.data})
	} else if res.text != nil {
		var b strings.Builder
		res.text(&b)
		_, err = io.WriteString(stdout, b.String())
	}
	if err != nil {
		return exitFailed
	}
	return code
}

func findCommand(words []string) (*command, []string) {
	var best *command
	bestN := 0
	for i := range commands {
		cmd := &commands[i]
		n := len(strings.Fields(cmd.name))
		if n < bestN || len(words) < n {
			continue
		}
		if strings.Join(words[:n], " ") == cmd.name {
			best, bestN = cmd, n
		}
	}
	if best == nil {
		return nil, nil
	}
	return best, words[bestN:]
}

// parseFlags parses flags anywhere among positional arguments.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	rest := args
	for {
		if err := fs.Parse(rest); err != nil {
			return nil, failf(exitUsage, "%s", strings.TrimSpace(err.Error()))
		}
		left := fs.Args()
		if len(left) == 0 {
			return pos, nil
		}
		pos = append(pos, left[0])
		rest = left[1:]
	}
}

// printable keeps text from a model list or a tracker from controlling the
// terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}
