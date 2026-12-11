// Package clispec prints a CLI Spec 0.3 document and the shared -o / --output
// handling for the katamaran commands.
package clispec

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/maci0/katamaran/internal/buildinfo"
	"github.com/maci0/katamaran/internal/logging"
)

// Command is one invocable command in the spec.
type Command struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Effects     string `json:"effects"`
	// Bare marks the word-less main command: invoked with no subcommand
	// word, so Gate accepts its schema word as a no-op prefix
	// ("<bin> serve --help"). Real subcommands (probe, schema, version)
	// are never Bare. Not serialized: the schema document is unchanged.
	Bare bool `json:"-"`
	// UsageText is the subcommand's own help (for example factory
	// probe's --help output). When set, Gate prints it for
	// "help <cmd>" so the help word matches "<cmd> --help" instead of
	// falling back to the binary's full usage. "<cmd> --help" itself
	// reaches the caller's own parser. Not serialized.
	UsageText    string  `json:"-"`
	Cardinality  string  `json:"cardinality,omitempty"`
	OutputKind   string  `json:"output_kind,omitempty"`
	MediaType    string  `json:"media_type,omitempty"`
	StreamFormat string  `json:"stream_format,omitempty"`
	OutputFields []Field `json:"output_fields,omitempty"`
}

// Field is one JSON field a data command prints.
type Field struct {
	Name  string          `json:"name"`
	Type  string          `json:"type"`
	Items json.RawMessage `json:"items,omitempty"`
}

// Arg is one global argument.
type Arg struct {
	Name        string   `json:"name"`
	Short       string   `json:"short,omitempty"`
	Type        string   `json:"type"`
	Enum        []string `json:"enum,omitempty"`
	Default     string   `json:"default,omitempty"`
	Description string   `json:"description"`
}

// ErrorKind is one declared process failure.
type ErrorKind struct {
	Kind        string `json:"kind"`
	ExitCode    int    `json:"exit_code"`
	Description string `json:"description"`
}

// Doc is the top-level CLI Spec document.
type Doc struct {
	Clispec     string `json:"clispec"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	// ValueFlags names this binary's flags that take a separate-token
	// value (for example --mode). Gate's --output scan skips the token
	// after each, so `-o` or `--output` spelled as a flag value is never
	// mistaken for the output flag itself. Callers derive it from their
	// own FlagSet with ValueFlags, so it cannot drift from the flags the
	// binary accepts. Not serialized: the schema document is unchanged.
	ValueFlags []string `json:"-"`
	Output     struct {
		TTY   string `json:"tty"`
		Piped string `json:"piped"`
	} `json:"output"`
	GlobalArgs []Arg       `json:"global_args"`
	Commands   []Command   `json:"commands"`
	Errors     []ErrorKind `json:"errors"`
}

// Errors are the usage and failure kinds every command shares. Exit 2 also
// covers rejected configuration: a missing required environment variable or
// an invalid --log-format/--log-level value exits 2 in every binary, so the
// usage kind must say so or the schema understates the code it emits.
func Errors() []ErrorKind {
	return []ErrorKind{
		{Kind: "usage", ExitCode: 2, Description: "Unknown command, flag, a rejected flag value, or a rejected configuration value (including a missing required environment variable)."},
		{Kind: "failure", ExitCode: 1, Description: "The command was valid and did not finish."},
	}
}

// ErrorsWithSignal adds the signal exit used by the migration commands.
func ErrorsWithSignal() []ErrorKind {
	return append(Errors(), ErrorKind{
		Kind:        "interrupted",
		ExitCode:    130,
		Description: "The process received SIGINT or SIGTERM.",
	})
}

// New builds a document. schema and version are always invocable.
func New(name, version, description string, extra []Command, errors []ErrorKind) Doc {
	commands := make([]Command, 0, 2+len(extra))
	commands = append(commands, schemaCommand(), versionCommand())
	commands = append(commands, extra...)
	doc := Doc{
		Clispec:     "0.3",
		Name:        name,
		Version:     version,
		Description: description,
		GlobalArgs:  globalArgs(),
		Commands:    commands,
		Errors:      errors,
	}
	doc.Output.TTY = "text"
	doc.Output.Piped = "text"
	return doc
}

func schemaCommand() Command {
	return Command{
		Name:        "schema",
		Description: "Print this CLI spec document. Needs no config and no network.",
		Effects:     "read_only",
		Cardinality: "single",
		// Every top-level key Render emits, so a consumer validating the
		// document against this field list sees no undeclared key.
		OutputFields: []Field{
			{Name: "clispec", Type: "string"},
			{Name: "name", Type: "string"},
			{Name: "version", Type: "string"},
			{Name: "description", Type: "string"},
			{Name: "output", Type: "object"},
			{Name: "global_args", Type: "array", Items: json.RawMessage(`{"type":"object"}`)},
			{Name: "commands", Type: "array", Items: json.RawMessage(`{"type":"object"}`)},
			{Name: "errors", Type: "array", Items: json.RawMessage(`{"type":"object"}`)},
		},
	}
}

func versionCommand() Command {
	return Command{
		Name:         "version",
		Description:  "Print the product version.",
		Effects:      "read_only",
		Cardinality:  "single",
		OutputFields: []Field{{Name: "version", Type: "string"}},
	}
}

func globalArgs() []Arg {
	return []Arg{
		{
			Name:        "--output",
			Short:       "-o",
			Type:        "string",
			Enum:        []string{"auto", "text", "json"},
			Default:     "auto",
			Description: "Output format: auto, text, or json. auto stays text when piped. Log format stays on stderr.",
		},
		{
			Name:        "--help",
			Short:       "-h",
			Type:        "boolean",
			Description: "Show help and exit.",
		},
		{
			Name:        "--version",
			Short:       "-v",
			Type:        "boolean",
			Description: "Show version and exit.",
		},
	}
}

// ValueFlags derives the separate-token value flag names of fs: every
// flag whose value is not boolean. Callers pass the result to Gate so the
// --output scan and the binary's own parser agree on which token is a
// flag value, however the flag set grows.
func ValueFlags(fs *flag.FlagSet) []string {
	var names []string
	fs.VisitAll(func(f *flag.Flag) {
		if _, ok := f.Value.(boolFlag); ok {
			return
		}
		names = append(names, f.Name)
	})
	return names
}

type boolFlag interface{ IsBoolFlag() bool }

// valueFlagAt reports whether args[i] is a flag that takes its value as
// the next token. The --output scan uses it to skip flag values so a
// value spelled -o or --output is left for the real parser.
func valueFlagAt(arg string, valueFlags []string) bool {
	if len(valueFlags) == 0 || !strings.HasPrefix(arg, "-") {
		return false
	}
	name, _, hasEq := strings.Cut(arg, "=")
	if hasEq {
		return false
	}
	name = strings.TrimPrefix(name, "-")
	name = strings.TrimPrefix(name, "-")
	for _, flagName := range valueFlags {
		if name == flagName {
			return true
		}
	}
	return false
}

// TakeOutput removes -o / --output from args with no value-flag skipping.
// It is the exported form used by callers without a FlagSet to consult.
func TakeOutput(args []string) (mode string, rest []string, bad string) {
	return takeOutput(args, nil)
}

// takeOutput removes -o / --output from args. mode is auto when the flag is
// absent. bad is set when the value is missing or not auto, text, or json.
// On a bad value the mode from an earlier valid flag is preserved, so a
// caller that already asked for json still gets the json error envelope.
func takeOutput(args []string, valueFlags []string) (mode string, rest []string, bad string) {
	mode = "auto"
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if valueFlagAt(arg, valueFlags) && i+1 < len(args) {
			rest = append(rest, arg, args[i+1])
			i++
			continue
		}
		value, ok, consumed, err := outputValue(arg, args, i)
		if err != "" {
			return mode, nil, err
		}
		if ok {
			// Protocol enum: fold ASCII only, so a non-ASCII spelling
			// (e.g. dotted İ for i) fails validation instead of being
			// folded into a valid token it never spelled.
			value = logging.AsciiLower(value)
			if value != "auto" && value != "text" && value != "json" {
				return mode, nil, "Error: --output requires auto, text, or json"
			}
			mode = value
			i += consumed
			continue
		}
		rest = append(rest, arg)
	}
	return mode, rest, ""
}

func outputValue(arg string, args []string, i int) (value string, ok bool, consumed int, bad string) {
	switch {
	case arg == "-o" || arg == "--output" || arg == "-output":
		if i+1 >= len(args) {
			return "", false, 0, "Error: --output requires auto, text, or json"
		}
		return args[i+1], true, 1, ""
	case strings.HasPrefix(arg, "--output="):
		return strings.TrimPrefix(arg, "--output="), true, 0, ""
	case strings.HasPrefix(arg, "-output="):
		return strings.TrimPrefix(arg, "-output="), true, 0, ""
	case len(arg) > 2 && arg[0] == '-' && arg[1] == 'o' && !strings.HasPrefix(arg, "--"):
		return strings.TrimPrefix(arg[2:], "="), true, 0, ""
	default:
		return "", false, 0, ""
	}
}

// Gate handles schema, the version word, the help word, and a rejected
// --output. handled is true when the caller should exit with code.
// The caller prints the error envelope via Finish. usage prints the
// binary's own help text; it may be nil, in which case help falls back to a
// one-line usage string.
func Gate(args []string, stdout, stderr io.Writer, name, version string, doc Doc, usage ...func(io.Writer)) (mode string, rest []string, code int, handled bool) {
	usageFn := func(w io.Writer) { fmt.Fprintf(w, "usage: %s [command]\n", name) }
	if len(usage) > 0 && usage[0] != nil {
		usageFn = usage[0]
	}
	mode, rest, bad := takeOutput(args, doc.ValueFlags)
	if bad != "" {
		fmt.Fprintf(stderr, "%s\n\n", bad)
		usageFn(stderr)
		return mode, nil, 2, true
	}
	// The schema names the bare main command (migrate/serve/run/attach),
	// but invoking it is word-less, so a reader of the schema naturally
	// types "<bin> migrate --help" and, without this shim, gets exit 2
	// with the full usage on stderr for a help request. Accept the
	// declared word as a no-op prefix: "<bin> migrate --help" shows help
	// on stdout with exit 0, and "<bin> migrate <flags...>" runs the main
	// command exactly as the bare invocation does.
	if len(rest) > 0 && rest[0] != "schema" && rest[0] != "version" && rest[0] != "help" && isBareCommand(doc, rest[0]) {
		if len(rest) == 2 && isHelpArg(rest[1]) {
			usageFn(stdout)
			return mode, nil, 0, true
		}
		rest = rest[1:]
	}
	if len(rest) > 0 && rest[0] == "help" {
		switch {
		case len(rest) == 1:
			usageFn(stdout)
			return mode, nil, 0, true
		case len(rest) == 2 && isHelpArg(rest[1]):
			usageFn(stdout)
			return mode, nil, 0, true
		case len(rest) >= 2 && rest[1] == "schema":
			if len(rest) == 2 {
				fmt.Fprintf(stdout, "usage: %s schema [command]\n", name)
				return mode, nil, 0, true
			}
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\nusage: %s schema [command]\n", strings.Join(rest[2:], " "), name)
			return mode, nil, 2, true
		case len(rest) >= 2 && rest[1] == "version":
			if len(rest) == 2 {
				fmt.Fprintf(stdout, "usage: %s version\n", name)
				return mode, nil, 0, true
			}
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\nusage: %s version\n", strings.Join(rest[2:], " "), name)
			return mode, nil, 2, true
		case len(rest) == 2 && isCommand(doc, rest[1]):
			// The main command has no subcommand word (serve/migrate/run/
			// attach are invoked bare), so its help is the full usage.
			// A real subcommand with its own usage (factory probe) gets
			// that usage instead: `help probe` must match `probe --help`,
			// not print the daemon's full help.
			if cmd, ok := namedCommand(doc, rest[1]); ok && !cmd.Bare && !isSchemaOrVersion(cmd.Name) {
				if cmd.UsageText != "" {
					fmt.Fprint(stdout, cmd.UsageText)
				} else {
					fmt.Fprintf(stdout, "usage: %s %s\n", name, cmd.Name)
				}
				return mode, nil, 0, true
			}
			usageFn(stdout)
			return mode, nil, 0, true
		case len(rest) > 2 && isCommand(doc, rest[1]):
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n\n", strings.Join(rest[2:], " "))
			usageFn(stderr)
			return mode, nil, 2, true
		default:
			fmt.Fprintf(stderr, "Error: unknown help topic: %s\n\n", strings.Join(rest[1:], " "))
			usageFn(stderr)
			return mode, nil, 2, true
		}
	}
	if len(rest) > 0 && rest[0] == "schema" {
		return mode, nil, Emit(stdout, stderr, doc, rest[1:]), true
	}
	if len(rest) > 0 && rest[0] == "version" {
		if len(rest) == 1 {
			if err := buildinfo.WriteVersion(stdout, mode, name, version); err != nil {
				fmt.Fprintf(stderr, "Error: write version: %v\n", err)
				return mode, nil, 1, true
			}
			return mode, nil, 0, true
		}
		if isHelpArg(rest[1]) {
			if len(rest) == 2 {
				fmt.Fprintf(stdout, "usage: %s version\n", name)
				return mode, nil, 0, true
			}
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\nusage: %s version\n", strings.Join(rest[2:], " "), name)
			return mode, nil, 2, true
		}
		fmt.Fprintf(stderr, "Error: unexpected arguments: %s\nusage: %s version\n", strings.Join(rest[1:], " "), name)
		return mode, nil, 2, true
	}
	return mode, rest, 0, false
}

func isHelpArg(arg string) bool {
	return arg == "--help" || arg == "-h" || arg == "help"
}

// isBareCommand reports whether name is the schema's word-less main
// command, marked Bare by the caller. Real subcommands are never Bare:
// stripping one in Gate would route its arguments to the main command
// (katamaran-factory's probe must probe, not serve).
func isBareCommand(doc Doc, name string) bool {
	for _, cmd := range doc.Commands {
		if cmd.Name == name {
			return cmd.Bare
		}
	}
	return false
}

func isCommand(doc Doc, name string) bool {
	_, ok := namedCommand(doc, name)
	return ok
}

func namedCommand(doc Doc, name string) (Command, bool) {
	for _, cmd := range doc.Commands {
		if cmd.Name == name {
			return cmd, true
		}
	}
	return Command{}, false
}

func isSchemaOrVersion(name string) bool {
	return name == "schema" || name == "version"
}

// Emit writes the spec, or a usage line for schema --help.
func Emit(stdout, stderr io.Writer, doc Doc, path []string) int {
	for i, part := range path {
		if isHelpArg(part) {
			if i == len(path)-1 {
				if _, err := Render(doc, path[:i]); err != nil {
					fmt.Fprintf(stderr, "Error: unknown command: %s\nusage: %s schema [command]\n", strings.Join(path[:i], " "), doc.Name)
					return 2
				}
				fmt.Fprintf(stdout, "usage: %s schema [command]\n", doc.Name)
				return 0
			}
			fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(path[i+1:], " "))
			fmt.Fprintf(stderr, "usage: %s schema [command]\n", doc.Name)
			return 2
		}
		if strings.HasPrefix(part, "-") {
			fmt.Fprintf(stderr, "Error: unknown flag: %s\n", part)
			fmt.Fprintf(stderr, "usage: %s schema [command]\n", doc.Name)
			return 2
		}
	}
	body, err := Render(doc, path)
	if err != nil {
		fmt.Fprintf(stderr, "Error: unknown command: %s\nusage: %s schema [command]\n", strings.Join(path, " "), doc.Name)
		return 2
	}
	_, _ = stdout.Write(body)
	return 0
}

// Render returns the document, filtered to path when path is not empty.
func Render(doc Doc, path []string) ([]byte, error) {
	if len(path) > 0 {
		prefix := strings.Join(path, " ")
		filtered := make([]Command, 0, len(doc.Commands))
		for _, cmd := range doc.Commands {
			if cmd.Name == prefix || strings.HasPrefix(cmd.Name, prefix+" ") {
				filtered = append(filtered, cmd)
			}
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf("unknown command path")
		}
		doc.Commands = filtered
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Finish appends the error envelope when mode is json and code is a declared
// failure. Success and text mode write nothing.
func Finish(stderr io.Writer, mode string, code int) {
	if mode != "json" || code == 0 {
		return
	}
	kind, message := "", ""
	switch code {
	case 2:
		kind, message = "usage", "invalid arguments"
	case 1:
		kind, message = "failure", "command failed"
	case 130:
		kind, message = "interrupted", "interrupted by signal"
	default:
		return
	}
	enc := json.NewEncoder(stderr)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]map[string]string{"error": {"kind": kind, "message": message}})
}
