package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"agent-sandbox/internal/agent"
)

func usage() {
	fmt.Fprint(os.Stderr, `wsctl - workspace API CLI for agents

Environment:
  SANDBOXD_URL   sandboxd base URL (default http://127.0.0.1:8787)

Commands:
  state get <ws> [--envelope]
  state set <ws> [file|-] [--if-match ETAG] [--if-none-match ETAG]
  state patch <ws> <json|file|-> [--if-match ETAG]
  read <ws> <path>
  write <ws> <path> [file|-]
  list <ws> [path]
  tree <ws> [path]
  rm <ws> <path> [--recursive]
  mv <ws> <from> <to> [--overwrite]
  exec <ws> [--spec SPEC] [--json] <cmd...>
  attach <ws> [--spec SPEC]
  exec-on <compute-id> [--json] <cmd...>
  detach <compute-id>
`)
}

func main() {
	base := os.Getenv("SANDBOXD_URL")
	if base == "" {
		base = "http://127.0.0.1:8787"
	}
	c := agent.New(base)
	args := os.Args[1:]
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	var err error
	switch args[0] {
	case "state":
		err = cmdState(c, args[1:])
	case "read":
		err = cmdRead(c, args[1:])
	case "write":
		err = cmdWrite(c, args[1:])
	case "list":
		err = cmdList(c, args[1:])
	case "tree":
		err = cmdTree(c, args[1:])
	case "rm":
		err = cmdRm(c, args[1:])
	case "mv":
		err = cmdMv(c, args[1:])
	case "exec":
		err = cmdExec(c, args[1:])
	case "attach":
		err = cmdAttach(c, args[1:])
	case "exec-on":
		err = cmdExecOn(c, args[1:])
	case "detach":
		err = cmdDetach(c, args[1:])
	case "-h", "--help", "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wsctl:", err)
		os.Exit(1)
	}
}

func printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func readInput(path string) ([]byte, error) {
	if path == "" || path == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(path)
}

func readStateArg(arg string) (map[string]any, error) {
	var data []byte
	var err error
	trimmed := strings.TrimSpace(arg)
	if strings.HasPrefix(trimmed, "{") {
		data = []byte(arg)
	} else {
		data, err = readInput(arg)
		if err != nil {
			return nil, err
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("expected a JSON object: %v", err)
	}
	return obj, nil
}

func cmdState(c *agent.Client, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("state requires get|set|patch")
	}
	sub := args[0]
	fs := flag.NewFlagSet("state "+sub, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	envelope := fs.Bool("envelope", false, "print full state envelope")
	ifMatch := fs.String("if-match", "", "only write if current etag matches")
	ifNoneMatch := fs.String("if-none-match", "", "create-only with *")
	pos, err := parseArgs(fs, args[1:])
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch sub {
	case "get":
		if len(pos) != 1 {
			return fmt.Errorf("usage: wsctl state get <ws>")
		}
		st, err := c.GetState(ctx, pos[0])
		if err != nil {
			return err
		}
		if *envelope {
			return printJSON(st)
		}
		return printJSON(st.State)
	case "set":
		if len(pos) < 1 || len(pos) > 2 {
			return fmt.Errorf("usage: wsctl state set <ws> [file|-]")
		}
		file := ""
		if len(pos) == 2 {
			file = pos[1]
		}
		data, err := readInput(file)
		if err != nil {
			return err
		}
		var state map[string]any
		if err := json.Unmarshal(data, &state); err != nil || state == nil {
			return fmt.Errorf("state must be a JSON object: %v", err)
		}
		st, err := c.PutState(ctx, pos[0], state, *ifMatch, *ifNoneMatch)
		if err != nil {
			return err
		}
		return printJSON(st)
	case "patch":
		if len(pos) != 2 {
			return fmt.Errorf("usage: wsctl state patch <ws> <json|file|->")
		}
		patch, err := readStateArg(pos[1])
		if err != nil {
			return err
		}
		st, err := c.PatchState(ctx, pos[0], patch, *ifMatch)
		if err != nil {
			return err
		}
		return printJSON(st)
	default:
		return fmt.Errorf("unknown state subcommand %q", sub)
	}
}

// parseArgs allows flags before or after positional arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return pos, nil
}

func cmdRead(c *agent.Client, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: wsctl read <ws> <path>")
	}
	data, err := c.ReadFile(context.Background(), args[0], args[1])
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(data)
	return err
}

func cmdWrite(c *agent.Client, args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return fmt.Errorf("usage: wsctl write <ws> <path> [file|-]")
	}
	file := ""
	if len(args) == 3 {
		file = args[2]
	}
	data, err := readInput(file)
	if err != nil {
		return err
	}
	if err := c.WriteFile(context.Background(), args[0], args[1], data); err != nil {
		return err
	}
	return printJSON(map[string]any{"workspace": args[0], "path": args[1], "bytes": len(data)})
}

func cmdList(c *agent.Client, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: wsctl list <ws> [path]")
	}
	rel := ""
	if len(args) == 2 {
		rel = args[1]
	}
	entries, err := c.ListFiles(context.Background(), args[0], rel)
	if err != nil {
		return err
	}
	return printJSON(entries)
}

func cmdTree(c *agent.Client, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return fmt.Errorf("usage: wsctl tree <ws> [path]")
	}
	rel := ""
	if len(args) == 2 {
		rel = args[1]
	}
	entries, err := c.Tree(context.Background(), args[0], rel)
	if err != nil {
		return err
	}
	return printJSON(entries)
}

func cmdRm(c *agent.Client, args []string) error {
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	recursive := fs.Bool("recursive", false, "remove directories recursively")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: wsctl rm <ws> <path> [--recursive]")
	}
	if err := c.DeleteFile(context.Background(), pos[0], pos[1], *recursive); err != nil {
		return err
	}
	return printJSON(map[string]any{"workspace": pos[0], "path": pos[1], "deleted": true})
}

func cmdMv(c *agent.Client, args []string) error {
	fs := flag.NewFlagSet("mv", flag.ContinueOnError)
	overwrite := fs.Bool("overwrite", false, "overwrite destination")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		return fmt.Errorf("usage: wsctl mv <ws> <from> <to> [--overwrite]")
	}
	if err := c.MoveFile(context.Background(), pos[0], pos[1], pos[2], *overwrite); err != nil {
		return err
	}
	return printJSON(map[string]any{"workspace": pos[0], "from": pos[1], "to": pos[2], "moved": true})
}

func cmdExec(c *agent.Client, args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	spec := fs.String("spec", "", "compute spec (default cpu.small)")
	asJSON := fs.Bool("json", false, "print full JSON response")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("usage: wsctl exec <ws> [--spec SPEC] [--json] <cmd...>")
	}
	cmd := strings.Join(pos[1:], " ")
	res, err := c.Exec(context.Background(), pos[0], cmd, *spec)
	if err != nil {
		return err
	}
	if *asJSON {
		if err := printJSON(res); err != nil {
			return err
		}
	} else {
		fmt.Print(res.Stdout)
		if res.Stderr != "" {
			fmt.Fprint(os.Stderr, res.Stderr)
		}
	}
	if res.ExitCode != 0 {
		os.Exit(res.ExitCode)
	}
	return nil
}

func cmdAttach(c *agent.Client, args []string) error {
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	spec := fs.String("spec", "", "compute spec")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: wsctl attach <ws> [--spec SPEC]")
	}
	id, err := c.Attach(context.Background(), pos[0], *spec)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"compute_id": id})
}

func cmdExecOn(c *agent.Client, args []string) error {
	fs := flag.NewFlagSet("exec-on", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print full JSON response")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("usage: wsctl exec-on <compute-id> [--json] <cmd...>")
	}
	res, err := c.ExecOn(context.Background(), pos[0], strings.Join(pos[1:], " "))
	if err != nil {
		return err
	}
	if *asJSON {
		if err := printJSON(res); err != nil {
			return err
		}
	} else {
		fmt.Print(res.Stdout)
		if res.Stderr != "" {
			fmt.Fprint(os.Stderr, res.Stderr)
		}
	}
	if res.ExitCode != 0 {
		os.Exit(res.ExitCode)
	}
	return nil
}

func cmdDetach(c *agent.Client, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: wsctl detach <compute-id>")
	}
	if err := c.Detach(context.Background(), args[0]); err != nil {
		return err
	}
	return printJSON(map[string]any{"compute_id": args[0], "state": "detached"})
}
