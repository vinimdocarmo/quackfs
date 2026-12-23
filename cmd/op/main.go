package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	log "github.com/charmbracelet/log"
	"github.com/charmbracelet/x/term"
	"github.com/mattn/go-isatty"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/wiring"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

const (
	versionTagColumnWidth = 36
	timestampColumnWidth  = 30
	headColumnWidth       = 5
	cellPaddingLeft       = 1
	cellPaddingRight      = 1

	versionTagColumnHeader = "VERSION TAG"
	timestampColumnHeader  = "TIMESTAMP"
	headColumnHeader       = "HEAD"
	plainColumnGap         = 1
)

var errTerminalTooNarrow = errors.New("terminal is too narrow to display full Version Tags")

type headMutationError struct{ error }

func (e headMutationError) Unwrap() error { return e.error }

// snapshotStore is the subset of storage.Manager used by the op commands.
type snapshotStore interface {
	GetSnapshotHistory(ctx context.Context, filename string) ([]sqlc.VersionTag, string, error)
	SetHead(ctx context.Context, filename string, versionTag string) error
	DeleteHead(ctx context.Context, filename string) error
	Clone(ctx context.Context, source, target, versionTag string) error
}

type storageOpener func(*log.Logger) (snapshotStore, func(), error)

func main() {
	// Initialize logger first thing
	log := logger.New(os.Stderr)

	interactive := isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd())
	terminalWidth := 0
	if interactive {
		if width, _, err := term.GetSize(os.Stdout.Fd()); err == nil {
			terminalWidth = width
		}
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, interactive, terminalWidth, log, openStorageManager))
}

// run validates the command and flags before opening any database or object
// store connections.
func run(args []string, stdout, stderr io.Writer, interactive bool, terminalWidth int, log *log.Logger, open storageOpener) int {
	if len(args) < 1 {
		printUsage(stdout)
		return 1
	}

	command := args[0]
	switch command {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "log":
		return runLog(args[1:], stdout, stderr, interactive, terminalWidth, log, open)
	case "clone":
		return runClone(args[1:], stdout, stderr, log, open)
	case "head":
		return runHead(args[1:], stdout, stderr, log, open)
	default:
		fmt.Fprintf(stdout, "Unknown command: %s\n\n", command)
		printUsage(stdout)
		return 1
	}
}

// printUsage prints the usage information for the CLI tool
func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: op <command> [options]")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  log        - List all Snapshots for a specific Database File and indicate its Head")
	fmt.Fprintln(w, "  clone      - Create a new Database File sharing committed Snapshot Layers up to a Snapshot")
	fmt.Fprintln(w, "  head       - Set or clear a Database File's Head for time travel")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "For detailed command usage:")
	fmt.Fprintln(w, "  op log -h")
	fmt.Fprintln(w, "  op clone -h")
	fmt.Fprintln(w, "  op head -h")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  op log -file db.duckdb")
	fmt.Fprintln(w, "  op log -file db.duckdb -plain")
	fmt.Fprintln(w, "  op clone -source source.duckdb -target clone.duckdb -version-tag v1")
	fmt.Fprintln(w, "  op head set -file db.duckdb -version-tag v1")
	fmt.Fprintln(w, "  op head clear -file db.duckdb")
}

func newLogFlagSet() (*flag.FlagSet, *string, *bool) {
	logCmd := flag.NewFlagSet("log", flag.ContinueOnError)
	logCmd.SetOutput(io.Discard)
	logCmd.Usage = func() {}
	fileName := logCmd.String("file", "", "Target Database File to show Snapshot history for")
	plain := logCmd.Bool("plain", false, "Print Snapshot history as plain text without the interactive UI")
	return logCmd, fileName, plain
}

func printLogUsage(w io.Writer) {
	logCmd, _, _ := newLogFlagSet()
	fmt.Fprintln(w, "Usage: op log -file <filename> [-plain]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Options:")
	logCmd.SetOutput(w)
	logCmd.PrintDefaults()
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Plain output is also used automatically when stdout is not a terminal or too narrow.")
}

// validateLogArgs rejects a separate flag-looking token as the value of -file
// so that e.g. `op log -file -plain` reports usage instead of treating -plain
// as a filename. Filenames starting with '-' can still be passed as -file=-name.
func validateLogArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return nil
		}
		name := strings.TrimLeft(arg, "-")
		if name == "file" {
			if i+1 < len(args) && strings.HasPrefix(args[i+1], "-") {
				value := args[i+1]
				return fmt.Errorf("flag -file requires a filename, got flag %q; use -file=%s for filenames starting with '-'", value, value)
			}
			i++
			continue
		}
	}
	return nil
}

func newCloneFlagSet() (*flag.FlagSet, *string, *string, *string) {
	cloneCmd := flag.NewFlagSet("clone", flag.ContinueOnError)
	cloneCmd.SetOutput(io.Discard)
	cloneCmd.Usage = func() {}
	source := cloneCmd.String("source", "", "Source file to clone from")
	target := cloneCmd.String("target", "", "New target file to create")
	versionTag := cloneCmd.String("version-tag", "", "Version Tag to clone up to")
	return cloneCmd, source, target, versionTag
}

func printCloneUsage(w io.Writer) {
	cloneCmd, _, _, _ := newCloneFlagSet()
	fmt.Fprintln(w, "Usage: op clone -source <file> -target <file> -version-tag <tag>")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Options:")
	cloneCmd.SetOutput(w)
	cloneCmd.PrintDefaults()
}

// validateCloneArgs rejects flag-looking tokens as values for clone flags so
// that e.g. `op clone -source -target clone.duckdb` reports usage instead of
// treating -target as a filename. Values starting with '-' can still be passed
// with the -flag=value syntax.
func validateCloneArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			return nil
		}
		name := strings.TrimLeft(arg, "-")
		if strings.Contains(name, "=") {
			continue
		}
		switch name {
		case "source", "target", "version-tag":
			if i+1 < len(args) && strings.HasPrefix(args[i+1], "-") {
				value := args[i+1]
				return fmt.Errorf("flag -%s requires a value, got flag %q; use -%s=%s for values starting with '-'", name, value, name, value)
			}
			i++
		}
	}
	return nil
}

func runClone(args []string, stdout, stderr io.Writer, log *log.Logger, open storageOpener) int {
	cloneCmd, source, target, versionTag := newCloneFlagSet()

	if err := validateCloneArgs(args); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printCloneUsage(stderr)
		return 1
	}

	if err := cloneCmd.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printCloneUsage(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printCloneUsage(stderr)
		return 1
	}

	for _, required := range []struct {
		name  string
		value string
	}{
		{"source", *source},
		{"target", *target},
		{"version-tag", *versionTag},
	} {
		if required.value == "" {
			fmt.Fprintf(stderr, "Error: Missing required flag: -%s\n", required.name)
			printCloneUsage(stderr)
			return 1
		}
	}

	if cloneCmd.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: Unexpected arguments: %s\n\n", strings.Join(cloneCmd.Args(), " "))
		printCloneUsage(stderr)
		return 1
	}

	if err := storage.ValidateDatabaseFilename(*target); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printCloneUsage(stderr)
		return 1
	}

	sm, cleanup, err := open(log)
	if err != nil {
		fmt.Fprintf(stderr, "Error: Failed to initialize storage: %v\n", err)
		return 1
	}
	defer cleanup()

	if err := sm.Clone(context.Background(), *source, *target, *versionTag); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "Cloned %s at Version Tag %s to %s\n", *source, *versionTag, *target)
	return 0
}

func printHeadUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: op head <action> [options]")
	fmt.Fprintln(w, "Actions:")
	fmt.Fprintln(w, "  set        - Pin a Database File to a specific Snapshot for time travel")
	fmt.Fprintln(w, "  clear      - Remove a Database File's Head and re-enable writes")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "For detailed action usage:")
	fmt.Fprintln(w, "  op head set -h")
	fmt.Fprintln(w, "  op head clear -h")
}

// validateHeadArgs rejects separate flag-looking values for the string flags.
// The -flag=value syntax still accepts values that start with '-'.
func validateHeadArgs(args []string, flags *flag.FlagSet) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
			return nil
		}
		name := strings.TrimLeft(arg, "-")
		if flags.Lookup(name) != nil {
			if i+1 < len(args) && strings.HasPrefix(args[i+1], "-") {
				value := args[i+1]
				return fmt.Errorf("flag -%s requires a value, got flag %q; use -%s=%s for values starting with '-'", name, value, name, value)
			}
			i++
		}
	}
	return nil
}

func runHead(args []string, stdout, stderr io.Writer, log *log.Logger, open storageOpener) int {
	if len(args) < 1 {
		printHeadUsage(stderr)
		return 1
	}

	action := args[0]
	switch action {
	case "-h", "--help", "help":
		printHeadUsage(stdout)
		return 0
	case "set", "clear":
		return runHeadAction(action, args[1:], stdout, stderr, log, open)
	default:
		fmt.Fprintf(stderr, "Unknown head action: %s\n\n", action)
		printHeadUsage(stderr)
		return 1
	}
}

func runHeadAction(action string, args []string, stdout, stderr io.Writer, log *log.Logger, open storageOpener) int {
	cmd := flag.NewFlagSet("head "+action, flag.ContinueOnError)
	cmd.SetOutput(io.Discard)
	cmd.Usage = func() {}
	fileName := cmd.String("file", "", "Target file")
	usage := "Usage: op head " + action + " -file <filename>"
	var versionTag string
	if action == "set" {
		cmd.StringVar(&versionTag, "version-tag", "", "Version Tag to set as Head")
		usage += " -version-tag <tag>"
	}
	printUsage := func(w io.Writer) {
		fmt.Fprintln(w, usage)
		fmt.Fprintln(w, "\nOptions:")
		cmd.SetOutput(w)
		cmd.PrintDefaults()
	}

	if err := validateHeadArgs(args, cmd); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printUsage(stderr)
		return 1
	}

	if err := cmd.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printUsage(stderr)
		return 1
	}

	if *fileName == "" {
		fmt.Fprintln(stderr, "Error: Missing required flag: -file")
		printUsage(stderr)
		return 1
	}
	if action == "set" && versionTag == "" {
		fmt.Fprintln(stderr, "Error: Missing required flag: -version-tag")
		printUsage(stderr)
		return 1
	}

	if cmd.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: Unexpected arguments: %s\n\n", strings.Join(cmd.Args(), " "))
		printUsage(stderr)
		return 1
	}

	sm, cleanup, err := open(log)
	if err != nil {
		fmt.Fprintf(stderr, "Error: Failed to initialize storage: %v\n", err)
		return 1
	}
	defer cleanup()

	ctx := context.Background()
	if action == "set" {
		err = sm.SetHead(ctx, *fileName, versionTag)
	} else {
		err = sm.DeleteHead(ctx, *fileName)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	if action == "set" {
		fmt.Fprintf(stdout, "Set Head for %s to the Snapshot at Version Tag %s\n", *fileName, versionTag)
	} else {
		fmt.Fprintf(stdout, "Cleared Head for %s\n", *fileName)
	}
	return 0
}

func shouldUsePlainOutput(plain, interactive bool, terminalWidth int) bool {
	return plain || !interactive || terminalWidth < minimumInteractiveWidth()
}

func runLog(args []string, stdout, stderr io.Writer, interactive bool, terminalWidth int, log *log.Logger, open storageOpener, uiOptions ...tea.ProgramOption) int {
	logCmd, fileName, plain := newLogFlagSet()

	if err := validateLogArgs(args); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printLogUsage(stderr)
		return 1
	}

	if err := logCmd.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printLogUsage(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printLogUsage(stderr)
		return 1
	}

	if *fileName == "" {
		fmt.Fprintln(stderr, "Error: Missing required flag: -file")
		printLogUsage(stderr)
		return 1
	}

	if logCmd.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: Unexpected arguments: %s\n\n", strings.Join(logCmd.Args(), " "))
		printLogUsage(stderr)
		return 1
	}

	sm, cleanup, err := open(log)
	if err != nil {
		log.Error("Failed to initialize storage", "error", err)
		return 1
	}
	defer cleanup()

	ctx := context.Background()

	versionTags, headVersionTag, err := sm.GetSnapshotHistory(ctx, *fileName)
	if err != nil {
		log.Error("Failed to get Snapshot history", "error", err)
		return 1
	}

	if len(versionTags) == 0 {
		fmt.Fprintf(stdout, "No Snapshots found for Database File: %s\n", *fileName)
		return 0
	}

	if shouldUsePlainOutput(*plain, interactive, terminalWidth) {
		printPlainVersionTags(stdout, *fileName, versionTags, headVersionTag)
		return 0
	}

	if err := runBubbleteaUI(versionTags, headVersionTag, *fileName, sm, uiOptions...); err != nil {
		var mutationErr headMutationError
		if errors.As(err, &mutationErr) {
			fmt.Fprintf(stderr, "Error: %v\n", mutationErr)
			return 1
		}
		if !errors.Is(err, errTerminalTooNarrow) {
			log.Error("Failed to run interactive UI, falling back to plain output", "error", err)
		}
		printPlainVersionTags(stdout, *fileName, versionTags, headVersionTag)
	}

	return 0
}

// printPlainVersions renders Snapshot history directly to w without using the
// alternate screen, suitable for non-interactive terminals, pipes, and scripts.
func printPlainVersionTags(w io.Writer, fileName string, versionTags []sqlc.VersionTag, headTag string) {
	rowWidth := versionTagColumnWidth + plainColumnGap + timestampColumnWidth + plainColumnGap + len(headColumnHeader)
	fmt.Fprintf(w, "Snapshot history for Database File: %s\n", fileName)
	fmt.Fprintf(w, "%-*s %-*s %s\n", versionTagColumnWidth, versionTagColumnHeader, timestampColumnWidth, timestampColumnHeader, headColumnHeader)
	fmt.Fprintln(w, strings.Repeat("-", rowWidth))
	for _, versionTag := range versionTags {
		headIndicator := ""
		if versionTag.Tag == headTag {
			headIndicator = "<---"
		}
		fmt.Fprintf(w, "%-*s %-*s %s\n", versionTagColumnWidth, versionTag.Tag, timestampColumnWidth, formatTimestamp(versionTag), headIndicator)
	}
}

func formatTimestamp(versionTag sqlc.VersionTag) string {
	if versionTag.CreatedAt.Valid {
		return versionTag.CreatedAt.Time.Format("2006-01-02 15:04:05.000")
	}
	return "N/A"
}

// Model represents the UI state
type Model struct {
	table                 table.Model
	fileName              string
	headVersionTag        string
	versionTags           []sqlc.VersionTag
	sm                    snapshotStore
	sessionCtx            context.Context
	headMutationPending   bool
	lastHeadMutationError error
	tooNarrow             bool
	quitting              bool
}

type headMutationResult struct {
	versionTag string
	err        error
}

// Init initializes the model
func (m Model) Init() tea.Cmd {
	return nil
}

// Update handles user input and updates the model
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.quitting {
		return m, nil
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width < minimumInteractiveWidth() {
			m.tooNarrow = true
			return m.quit()
		}
	case headMutationResult:
		m.headMutationPending = false
		if msg.err != nil {
			m.lastHeadMutationError = msg.err
			return m, nil
		}
		m.headVersionTag = msg.versionTag
		m.table = m.refreshTableModel()
		return m, nil
	case tea.KeyMsg:
		switch key := msg.String(); key {
		case "q", "ctrl+c":
			return m.quit()
		case "enter", "d":
			if m.headMutationPending {
				return m, nil
			}
			var versionTag string
			if key == "enter" {
				row := m.table.SelectedRow()
				if len(row) == 0 {
					return m, nil
				}
				versionTag = row[0]
			}
			m.headMutationPending = true
			ctx, store, fileName := m.sessionCtx, m.sm, m.fileName
			return m, func() tea.Msg {
				if key == "enter" {
					return headMutationResult{versionTag: versionTag, err: store.SetHead(ctx, fileName, versionTag)}
				}
				return headMutationResult{err: store.DeleteHead(ctx, fileName)}
			}
		}
	}
	var cmd tea.Cmd
	m.table, cmd = m.table.Update(msg)
	return m, cmd
}

func (m Model) quit() (tea.Model, tea.Cmd) {
	m.quitting = true
	return m, tea.Quit
}

// View renders the current UI state
func (m Model) View() string {
	title := lipgloss.NewStyle().
		Foreground(lipgloss.Color("#FFFDF5")).
		Background(lipgloss.Color("#4A5568")).
		Padding(0, 1).
		Bold(true).
		Width(len(m.fileName) + 24).
		Render(fmt.Sprintf(" Snapshot History for: %s ", m.fileName))

	helpText := lipgloss.NewStyle().
		Foreground(lipgloss.Color("#626262")).
		Render("↑/↓: Navigate • enter: Set as Head • d: Delete Head • q: Quit")
	if m.headMutationPending && !m.quitting {
		helpText = "Updating Head…\n" + helpText
	}
	if m.lastHeadMutationError != nil {
		helpText = fmt.Sprintf("Error: %v\n%s", m.lastHeadMutationError, helpText)
	}

	spacer := lipgloss.NewStyle().Height(1).Render("")

	return lipgloss.JoinVertical(
		lipgloss.Left,
		title,
		spacer,
		m.table.View(),
		spacer,
		helpText,
	)
}

func logTableColumns() []table.Column {
	return []table.Column{
		{Title: versionTagColumnHeader, Width: versionTagColumnWidth},
		{Title: timestampColumnHeader, Width: timestampColumnWidth},
		{Title: headColumnHeader, Width: headColumnWidth},
	}
}

func tableWidth(columns []table.Column) int {
	width := 0
	for _, column := range columns {
		width += column.Width + cellPaddingLeft + cellPaddingRight
	}
	return width
}

func minimumInteractiveWidth() int {
	return tableWidth(logTableColumns())
}

func (m Model) refreshTableModel() table.Model {
	columns := logTableColumns()

	rows := make([]table.Row, len(m.versionTags))
	for i, v := range m.versionTags {
		headIndicator := ""
		if v.Tag == m.headVersionTag {
			headIndicator = "✓"
		}

		rows[i] = table.Row{v.Tag, formatTimestamp(v), headIndicator}
	}

	t := table.New(
		table.WithColumns(columns),
		table.WithRows(rows),
		table.WithFocused(true),
		table.WithHeight(10),
		table.WithWidth(tableWidth(columns)),
	)

	s := table.DefaultStyles()
	s.Header = s.Header.
		BorderStyle(lipgloss.NormalBorder()).
		BorderForeground(lipgloss.Color("240")).
		BorderBottom(true).
		Bold(true)
	s.Selected = s.Selected.
		Foreground(lipgloss.Color("229")).
		Background(lipgloss.Color("57")).
		Bold(true)
	s.Cell = s.Cell.
		PaddingLeft(cellPaddingLeft).
		PaddingRight(cellPaddingRight)
	t.SetStyles(s)

	// Set the cursor to the Head Snapshot if it exists
	if m.headVersionTag != "" {
		for i, v := range m.versionTags {
			if v.Tag == m.headVersionTag {
				t.SetCursor(i)
				break
			}
		}
	}

	return t
}

func runBubbleteaUI(versionTags []sqlc.VersionTag, headVersionTag string, fileName string, sm snapshotStore, options ...tea.ProgramOption) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := Model{
		fileName:       fileName,
		headVersionTag: headVersionTag,
		versionTags:    versionTags,
		sm:             sm,
		sessionCtx:     ctx,
	}

	m.table = m.refreshTableModel()

	p := tea.NewProgram(m, append([]tea.ProgramOption{tea.WithAltScreen()}, options...)...)
	finalModel, err := p.Run()
	final, _ := finalModel.(Model)
	if final.headMutationPending {
		return headMutationError{errors.Join(errors.New("head operation outcome is unknown"), final.lastHeadMutationError)}
	}
	if final.lastHeadMutationError != nil {
		return headMutationError{final.lastHeadMutationError}
	}
	if err != nil {
		return err
	}
	if final.tooNarrow {
		return errTerminalTooNarrow
	}
	return nil
}

// openStorageManager connects to PostgreSQL for command execution. It is only
// called after command-line validation succeeds. The op tool is metadata-only,
// so the Manager's object store rejects any data access.
func openStorageManager(log *log.Logger) (snapshotStore, func(), error) {
	sm, cleanup, err := wiring.OpenMetadata(log)
	if err != nil {
		return nil, func() {}, err
	}
	return sm, cleanup, nil
}
