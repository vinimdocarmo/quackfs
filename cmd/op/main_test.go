package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	charmlog "github.com/charmbracelet/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
)

const (
	headTag   = "123e4567-e89b-12d3-a456-426614174000"
	olderTag  = "223e4567-e89b-12d3-a456-426614174111"
	fileName  = "db.duckdb"
	timestamp = "2026-12-20 10:11:12.000"
)

var testLogger = charmlog.NewWithOptions(io.Discard, charmlog.Options{})

type fakeSnapshotStore struct {
	versionTags       []sqlc.VersionTag
	head              string
	requestedFile     string
	cloneSource       string
	cloneTarget       string
	cloneVersionTag   string
	cloneErr          error
	setHeadCalls      int
	setHeadFile       string
	setHeadVersionTag string
	setHeadErr        error
	clearHeadCalls    int
	clearHeadFile     string
	clearHeadErr      error
}

func (f *fakeSnapshotStore) Clone(_ context.Context, source, target, versionTag string) error {
	f.cloneSource = source
	f.cloneTarget = target
	f.cloneVersionTag = versionTag
	return f.cloneErr
}

func (f *fakeSnapshotStore) GetSnapshotHistory(_ context.Context, filename string) ([]sqlc.VersionTag, string, error) {
	f.requestedFile = filename
	return f.versionTags, f.head, nil
}

func (f *fakeSnapshotStore) SetHead(_ context.Context, filename string, versionTag string) error {
	f.setHeadCalls++
	f.setHeadFile = filename
	f.setHeadVersionTag = versionTag
	if f.setHeadErr == nil {
		f.head = versionTag
	}
	return f.setHeadErr
}

func (f *fakeSnapshotStore) DeleteHead(_ context.Context, filename string) error {
	f.clearHeadCalls++
	f.clearHeadFile = filename
	if f.clearHeadErr == nil {
		f.head = ""
	}
	return f.clearHeadErr
}

func testVersionTags() []sqlc.VersionTag {
	created := sql.NullTime{
		Time:  time.Date(2026, 12, 20, 10, 11, 12, 0, time.UTC),
		Valid: true,
	}
	return []sqlc.VersionTag{
		{ID: 2, Tag: headTag, CreatedAt: created},
		{ID: 1, Tag: olderTag, CreatedAt: created},
	}
}

func TestFlagValidationHappensBeforeStorageConnection(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantCode     int
		wantContains []string
	}{
		{
			name:         "log help",
			args:         []string{"log", "-h"},
			wantCode:     0,
			wantContains: []string{"Usage: op log", "-file", "-plain"},
		},
		{
			name:         "top-level help",
			args:         []string{"-h"},
			wantCode:     0,
			wantContains: []string{"Usage: op <command>", "op log -h"},
		},
		{
			name:         "unknown subcommand",
			args:         []string{"bogus"},
			wantCode:     1,
			wantContains: []string{"Unknown command: bogus", "Usage: op <command>"},
		},
		{
			name:         "missing required file flag",
			args:         []string{"log"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -file", "Usage: op log -file"},
		},
		{
			name:         "unknown flag",
			args:         []string{"log", "-bogus"},
			wantCode:     1,
			wantContains: []string{"flag provided but not defined: -bogus", "Usage: op log -file"},
		},
		{
			name:         "file flag missing value",
			args:         []string{"log", "-file"},
			wantCode:     1,
			wantContains: []string{"flag needs an argument: -file", "Usage: op log -file"},
		},
		{
			name:         "unexpected positional argument",
			args:         []string{"log", "-file", fileName, "extra"},
			wantCode:     1,
			wantContains: []string{"Unexpected arguments: extra", "Usage: op log -file"},
		},
		{
			name:         "help flag consumed as file value",
			args:         []string{"log", "-file", "-h"},
			wantCode:     1,
			wantContains: []string{"flag -file requires a filename", "Usage: op log -file"},
		},
		{
			name:         "plain flag consumed as file value",
			args:         []string{"log", "-file", "-plain"},
			wantCode:     1,
			wantContains: []string{"flag -file requires a filename", "Usage: op log -file"},
		},
		{
			name:         "double-dash file flag followed by flag",
			args:         []string{"log", "--file", "-plain"},
			wantCode:     1,
			wantContains: []string{"flag -file requires a filename", "Usage: op log -file"},
		},
		{
			name:         "clone help",
			args:         []string{"clone", "-h"},
			wantCode:     0,
			wantContains: []string{"Usage: op clone -source", "-target", "-version-tag"},
		},
		{
			name:         "clone missing all flags",
			args:         []string{"clone"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -source", "Usage: op clone"},
		},
		{
			name:         "clone missing target",
			args:         []string{"clone", "-source", "source.duckdb", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -target", "Usage: op clone"},
		},
		{
			name:         "clone missing Version Tag",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "target.duckdb"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -version-tag", "Usage: op clone"},
		},
		{
			name:         "clone unknown flag",
			args:         []string{"clone", "-bogus"},
			wantCode:     1,
			wantContains: []string{"flag provided but not defined: -bogus", "Usage: op clone"},
		},
		{
			name:         "clone flag missing value",
			args:         []string{"clone", "-source"},
			wantCode:     1,
			wantContains: []string{"flag needs an argument: -source", "Usage: op clone"},
		},
		{
			name:         "clone flag consumed as value",
			args:         []string{"clone", "-source", "-target", "target.duckdb", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"flag -source requires a value", "Usage: op clone"},
		},
		{
			name:         "clone unexpected argument",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "target.duckdb", "-version-tag", "v1", "extra"},
			wantCode:     1,
			wantContains: []string{"Unexpected arguments: extra", "Usage: op clone"},
		},
		{
			name:         "clone rejects wal target",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "target.duckdb.wal", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", "target.duckdb.wal"},
		},
		{
			name:         "clone rejects path in target",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "dir/target.duckdb", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", "dir/target.duckdb"},
		},
		{
			name:         "clone rejects invalid extension target",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "target.txt", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", "target.txt"},
		},
		{
			name:         "clone rejects legacy bare tmp target",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "tmp", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", `"tmp"`, "251 bytes"},
		},
		{
			name:         "clone rejects legacy bare duckdb target",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "duckdb", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", `"duckdb"`},
		},
		{
			name:         "clone rejects target over byte limit",
			args:         []string{"clone", "-source", "source.duckdb", "-target", strings.Repeat("a", 245) + ".duckdb", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", "251 bytes"},
		},
		{
			name:         "clone rejects target with nul byte",
			args:         []string{"clone", "-source", "source.duckdb", "-target", "bad\x00.duckdb", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"Invalid target filename", "NUL"},
		},
		{
			name:         "head help",
			args:         []string{"head", "-h"},
			wantCode:     0,
			wantContains: []string{"Usage: op head <action>", "op head set -h", "op head clear -h"},
		},
		{
			name:         "head without action",
			args:         []string{"head"},
			wantCode:     1,
			wantContains: []string{"Usage: op head <action>"},
		},
		{
			name:         "head unknown action",
			args:         []string{"head", "bogus"},
			wantCode:     1,
			wantContains: []string{"Unknown head action: bogus", "Usage: op head <action>"},
		},
		{
			name:         "head set help",
			args:         []string{"head", "set", "-h"},
			wantCode:     0,
			wantContains: []string{"Usage: op head set -file", "-version-tag"},
		},
		{
			name:         "head set missing all flags",
			args:         []string{"head", "set"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -file", "Usage: op head set"},
		},
		{
			name:         "head set missing Version Tag",
			args:         []string{"head", "set", "-file", "db.duckdb"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -version-tag", "Usage: op head set"},
		},
		{
			name:         "head set unknown flag",
			args:         []string{"head", "set", "-bogus"},
			wantCode:     1,
			wantContains: []string{"flag provided but not defined: -bogus", "Usage: op head set"},
		},
		{
			name:         "head set flag missing value",
			args:         []string{"head", "set", "-file"},
			wantCode:     1,
			wantContains: []string{"flag needs an argument: -file", "Usage: op head set"},
		},
		{
			name:         "head set file flag consumed as value",
			args:         []string{"head", "set", "-file", "-version-tag", "v1"},
			wantCode:     1,
			wantContains: []string{"flag -file requires a value", "Usage: op head set"},
		},
		{
			name:         "head set version-tag flag consumed as value",
			args:         []string{"head", "set", "-file", "db.duckdb", "-version-tag", "-plain"},
			wantCode:     1,
			wantContains: []string{"flag -version-tag requires a value", "Usage: op head set"},
		},
		{
			name:         "head set unexpected argument",
			args:         []string{"head", "set", "-file", "db.duckdb", "-version-tag", "v1", "extra"},
			wantCode:     1,
			wantContains: []string{"Unexpected arguments: extra", "Usage: op head set"},
		},
		{
			name:         "head clear help",
			args:         []string{"head", "clear", "-h"},
			wantCode:     0,
			wantContains: []string{"Usage: op head clear -file"},
		},
		{
			name:         "head clear missing file",
			args:         []string{"head", "clear"},
			wantCode:     1,
			wantContains: []string{"Missing required flag: -file", "Usage: op head clear"},
		},
		{
			name:         "head clear unknown flag",
			args:         []string{"head", "clear", "-bogus"},
			wantCode:     1,
			wantContains: []string{"flag provided but not defined: -bogus", "Usage: op head clear"},
		},
		{
			name:         "head clear help flag consumed as file value",
			args:         []string{"head", "clear", "-file", "-h"},
			wantCode:     1,
			wantContains: []string{"flag -file requires a value", "Usage: op head clear"},
		},
		{
			name:         "head clear unexpected argument",
			args:         []string{"head", "clear", "-file", "db.duckdb", "extra"},
			wantCode:     1,
			wantContains: []string{"Unexpected arguments: extra", "Usage: op head clear"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openCalls := 0
			open := func(*charmlog.Logger) (snapshotStore, func(), error) {
				openCalls++
				return &fakeSnapshotStore{}, func() {}, nil
			}

			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr, true, minimumInteractiveWidth(), testLogger, open)

			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, 0, openCalls, "storage must not be opened before flag validation succeeds")
			output := stdout.String() + stderr.String()
			for _, want := range tc.wantContains {
				assert.Contains(t, output, want)
			}
		})
	}
}

func TestCloneInvokesStorage(t *testing.T) {
	store := &fakeSnapshotStore{}
	openCalls := 0
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		openCalls++
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"clone", "-source", "source.duckdb", "-target", "target.duckdb", "-version-tag", "v1"},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 0, code)
	assert.Equal(t, 1, openCalls)
	assert.Equal(t, "source.duckdb", store.cloneSource)
	assert.Equal(t, "target.duckdb", store.cloneTarget)
	assert.Equal(t, "v1", store.cloneVersionTag)
	assert.Contains(t, stdout.String(), "target.duckdb")
	assert.Empty(t, stderr.String())
}

func TestClonePreservesLeadingSpaceTarget(t *testing.T) {
	store := &fakeSnapshotStore{}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"clone", "-source", "source.duckdb", "-target", " leading.duckdb", "-version-tag", "v1"},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 0, code)
	assert.Equal(t, " leading.duckdb", store.cloneTarget)
	assert.Empty(t, stderr.String())
}

func TestCloneReportsStorageErrorsCleanly(t *testing.T) {
	store := &fakeSnapshotStore{cloneErr: fmt.Errorf("target file %q already exists", "target.duckdb")}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"clone", "-source", "source.duckdb", "-target", "target.duckdb", "-version-tag", "v1"},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 1, code)
	assert.Contains(t, stderr.String(), "already exists")
	assert.Empty(t, stdout.String())
}

func TestHeadSetInvokesStorage(t *testing.T) {
	store := &fakeSnapshotStore{}
	openCalls := 0
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		openCalls++
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"head", "set", "-file", "db.duckdb", "-version-tag", headTag},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 0, code)
	assert.Equal(t, 1, openCalls)
	assert.Equal(t, 1, store.setHeadCalls, "SetHead must be called exactly once")
	assert.Equal(t, "db.duckdb", store.setHeadFile)
	assert.Equal(t, headTag, store.setHeadVersionTag)
	assert.Equal(t, 0, store.clearHeadCalls)
	assert.Contains(t, stdout.String(), "db.duckdb")
	assert.Contains(t, stdout.String(), headTag)
	assert.Empty(t, stderr.String())
}

func TestHeadClearInvokesStorage(t *testing.T) {
	store := &fakeSnapshotStore{}
	openCalls := 0
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		openCalls++
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"head", "clear", "-file", "db.duckdb"},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 0, code)
	assert.Equal(t, 1, openCalls)
	assert.Equal(t, 1, store.clearHeadCalls, "DeleteHead must be called exactly once")
	assert.Equal(t, "db.duckdb", store.clearHeadFile)
	assert.Equal(t, 0, store.setHeadCalls)
	assert.Contains(t, stdout.String(), "db.duckdb")
	assert.Empty(t, stderr.String())
}

func TestHeadSetReportsStorageErrorsCleanly(t *testing.T) {
	store := &fakeSnapshotStore{setHeadErr: fmt.Errorf("failed to resolve Version Tag %q", "v1")}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"head", "set", "-file", "db.duckdb", "-version-tag", "v1"},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 1, code)
	assert.Equal(t, 1, store.setHeadCalls)
	assert.Contains(t, stderr.String(), "failed to resolve Version Tag")
	assert.Empty(t, stdout.String())
}

func TestHeadClearReportsStorageErrorsCleanly(t *testing.T) {
	store := &fakeSnapshotStore{clearHeadErr: fmt.Errorf("failed to get file ID")}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run(
		[]string{"head", "clear", "-file", "db.duckdb"},
		&stdout, &stderr, false, 0, testLogger, open,
	)

	require.Equal(t, 1, code)
	assert.Equal(t, 1, store.clearHeadCalls)
	assert.Contains(t, stderr.String(), "failed to get file ID")
	assert.Empty(t, stdout.String())
}

func TestPlainModePrintsFullVersionTags(t *testing.T) {
	store := &fakeSnapshotStore{versionTags: testVersionTags(), head: headTag}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	// interactive=true ensures -plain is what selects plain output.
	code := run([]string{"log", "-file", fileName, "-plain"}, &stdout, &stderr, true, minimumInteractiveWidth(), testLogger, open)

	require.Equal(t, 0, code)
	out := stdout.String()
	assert.Contains(t, out, headTag)
	assert.Contains(t, out, olderTag)
	assert.Contains(t, out, timestamp)
	assert.NotContains(t, out, "Error running UI")
	assert.NotContains(t, out, "\x1b[?1049h", "plain output must not enter the alternate screen")

	var headLine, olderLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, headTag) {
			headLine = line
		}
		if strings.Contains(line, olderTag) {
			olderLine = line
		}
	}
	require.NotEmpty(t, headLine)
	require.NotEmpty(t, olderLine)
	assert.Contains(t, headLine, "<---", "Head Version Tag should be marked")
	assert.NotContains(t, olderLine, "<---", "non-Head Version Tag should not be marked")
}

func TestNonTTYOutputFallsBackToPlainMode(t *testing.T) {
	store := &fakeSnapshotStore{versionTags: testVersionTags(), head: headTag}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"log", "-file", fileName}, &stdout, &stderr, false, 0, testLogger, open)

	require.Equal(t, 0, code)
	out := stdout.String()
	assert.Contains(t, out, headTag)
	assert.Contains(t, out, olderTag)
	assert.Contains(t, out, timestamp)
	assert.NotContains(t, out, "Error running UI")
	assert.NotContains(t, out, "\x1b[?1049h", "non-TTY output must not enter the alternate screen")
}

func TestLegitimateFlagLikeFilenamesStillWork(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantFileName string
	}{
		{
			name:         "equals syntax allows leading dash",
			args:         []string{"log", "-file=-h"},
			wantFileName: "-h",
		},
		{
			name:         "relative path allows leading dash filename",
			args:         []string{"log", "-file", "./-plain"},
			wantFileName: "./-plain",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeSnapshotStore{}
			openCalls := 0
			open := func(*charmlog.Logger) (snapshotStore, func(), error) {
				openCalls++
				return store, func() {}, nil
			}

			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr, false, 0, testLogger, open)

			require.Equal(t, 0, code)
			assert.Equal(t, 1, openCalls)
			assert.Equal(t, tc.wantFileName, store.requestedFile)
			assert.Empty(t, stderr.String())
		})
	}
}

func TestNarrowInteractiveTerminalFallsBackToPlainOutput(t *testing.T) {
	store := &fakeSnapshotStore{versionTags: testVersionTags(), head: headTag}
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}

	for _, width := range []int{0, 36, minimumInteractiveWidth() - 1} {
		t.Run(fmt.Sprintf("width %d", width), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run([]string{"log", "-file", fileName}, &stdout, &stderr, true, width, testLogger, open)

			require.Equal(t, 0, code)
			out := stdout.String()
			assert.NotContains(t, out, "\x1b[?1049h", "narrow terminal must not enter the alternate screen")
			assert.NotContains(t, out, "Error running UI")
			var tagLine string
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, headTag) {
					tagLine = line
				}
			}
			require.NotEmpty(t, tagLine, "full tag must start at column 0 in narrow plain output")
		})
	}
}

func TestPlainOutputSelectionThreshold(t *testing.T) {
	minWidth := minimumInteractiveWidth()
	assert.False(t, shouldUsePlainOutput(false, true, minWidth))
	assert.True(t, shouldUsePlainOutput(false, true, minWidth-1))
	assert.True(t, shouldUsePlainOutput(false, false, minWidth))
	assert.True(t, shouldUsePlainOutput(true, true, minWidth))
}

func TestInteractiveTableRendersFullVersionTags(t *testing.T) {
	m := Model{
		fileName:       fileName,
		headVersionTag: headTag,
		versionTags:    testVersionTags(),
	}
	m.table = m.refreshTableModel()

	view := m.View()
	assert.Contains(t, view, headTag, "interactive table must not truncate the Head Version Tag")
	assert.Contains(t, view, olderTag, "interactive table must not truncate older tags")
	assert.NotContains(t, view, "…", "interactive table should not truncate Version Tags")
	assert.GreaterOrEqual(t, m.table.Columns()[0].Width, len(headTag))

	maxLineWidth := 0
	for _, line := range strings.Split(view, "\n") {
		if width := lipgloss.Width(line); width > maxLineWidth {
			maxLineWidth = width
		}
	}
	assert.Equal(t, minimumInteractiveWidth(), maxLineWidth, "minimum terminal width must match rendered table width")
}

func TestInteractiveEnterPinsSelectedSnapshot(t *testing.T) {
	tests := []struct {
		name       string
		headAction []string
		wantHead   string
	}{
		{name: "after external clear", headAction: []string{"clear", "-file", fileName}, wantHead: headTag},
		{name: "after external set", headAction: []string{"set", "-file", fileName, "-version-tag", olderTag}, wantHead: headTag},
		{name: "on a different row", wantHead: olderTag},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeSnapshotStore{head: headTag}
			m := Model{fileName: fileName, headVersionTag: headTag, versionTags: testVersionTags(), sm: store, sessionCtx: context.Background()}
			m.table = m.refreshTableModel()

			var ui tea.Model = m
			if tc.headAction != nil {
				open := func(*charmlog.Logger) (snapshotStore, func(), error) {
					return store, func() {}, nil
				}
				code := run(append([]string{"head"}, tc.headAction...), io.Discard, io.Discard, false, 0, testLogger, open)
				require.Equal(t, 0, code)
			} else {
				ui, _ = ui.Update(tea.KeyMsg{Type: tea.KeyDown})
			}

			ui, cmd := ui.Update(tea.KeyMsg{Type: tea.KeyEnter})
			require.NotNil(t, cmd)
			assert.Contains(t, ui.View(), "Updating Head")
			assert.Regexp(t, headTag+"[^\n]*✓", ui.View())
			_, secondCmd := ui.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
			assert.Nil(t, secondCmd, "a second mutation must not start while the first is pending")
			ui, _ = ui.Update(cmd())

			assert.Equal(t, tc.wantHead, store.head)
			view := ui.View()
			assert.NotContains(t, view, "Updating Head")
			assert.Regexp(t, tc.wantHead+"[^\n]*✓", view)
			assert.Equal(t, 1, strings.Count(view, "✓"))
		})
	}
}

func TestInteractiveHeadFailureKeepsCheckMarkAndAllowsQuit(t *testing.T) {
	storeErr := fmt.Errorf("failed to get file ID")
	tests := []struct {
		name string
		key  tea.KeyMsg
	}{
		{name: "pin", key: tea.KeyMsg{Type: tea.KeyEnter}},
		{name: "clear", key: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeSnapshotStore{head: headTag, setHeadErr: storeErr, clearHeadErr: storeErr}
			m := Model{fileName: fileName, headVersionTag: headTag, versionTags: testVersionTags(), sm: store, sessionCtx: context.Background()}
			m.table = m.refreshTableModel()
			selected, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})

			updated, cmd := selected.Update(tc.key)

			require.NotNil(t, cmd)
			updated, cmd = updated.Update(cmd())
			assert.Nil(t, cmd, "a storage failure must leave the UI open")
			view := updated.View()
			assert.NotContains(t, view, "Updating Head")
			assert.Contains(t, view, "Error: "+storeErr.Error())
			assert.Regexp(t, headTag+"[^\n]*✓", view)
			assert.Equal(t, 1, strings.Count(view, "✓"))

			_, quit := updated.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
			require.NotNil(t, quit)
			assert.IsType(t, tea.QuitMsg{}, quit())
		})
	}
}

func TestInteractiveLogReportsHeadFailuresOnExit(t *testing.T) {
	down := tea.KeyMsg{Type: tea.KeyDown}
	enter := tea.KeyMsg{Type: tea.KeyEnter}
	clear := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}}
	quit := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}
	interrupt := tea.KeyMsg{Type: tea.KeyCtrlC}
	narrow := tea.WindowSizeMsg{Width: minimumInteractiveWidth() - 1}
	tests := []struct {
		name      string
		input     []tea.Msg
		failSet   bool
		failClear bool
		wantHead  string
		wantCode  int
	}{
		{name: "failed pin", input: []tea.Msg{down, enter, quit}, failSet: true, wantHead: headTag, wantCode: 1},
		{name: "failed clear", input: []tea.Msg{clear, interrupt}, failClear: true, wantHead: headTag, wantCode: 1},
		{name: "failed pin then narrow resize", input: []tea.Msg{down, enter, narrow}, failSet: true, wantHead: headTag, wantCode: 1},
		{name: "failed pin then successful clear", input: []tea.Msg{down, enter, clear, interrupt}, failSet: true, wantCode: 1},
		{name: "healthy pin", input: []tea.Msg{down, enter, quit}, wantHead: olderTag},
		{name: "clean quit", input: []tea.Msg{quit}, wantHead: headTag},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			storeErr := fmt.Errorf("failed to get file ID")
			store := &fakeSnapshotStore{head: headTag, versionTags: testVersionTags()}
			if tc.failSet {
				store.setHeadErr = storeErr
			}
			if tc.failClear {
				store.clearHeadErr = storeErr
			}
			mutationResultReceived := make(chan struct{}, 1)
			p, done, ctx := startInteractiveLog(t, store, tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
				if _, ok := msg.(headMutationResult); ok {
					mutationResultReceived <- struct{}{}
				}
				return msg
			}))
			for _, msg := range tc.input {
				p.Send(msg)
				if key, ok := msg.(tea.KeyMsg); ok && (key.String() == "enter" || key.String() == "d") {
					select {
					case <-mutationResultReceived:
					case <-ctx.Done():
						t.Fatal("head operation did not report a result")
					}
				}
			}

			result := waitForInteractiveLog(t, done, ctx)
			assert.Equal(t, tc.wantCode, result.code)
			if tc.wantCode == 1 {
				assert.Equal(t, "Error: "+storeErr.Error()+"\n", result.stderr)
			} else {
				assert.Empty(t, result.stderr)
			}
			assert.Empty(t, result.stdout, "no plain output after an interactive head mutation")
			assert.Equal(t, tc.wantHead, store.head)
		})
	}
}

type interactiveLogResult struct {
	code   int
	stdout string
	stderr string
}

type interactiveLogOutput struct {
	once  sync.Once
	ready chan struct{}
}

func (w *interactiveLogOutput) Write(data []byte) (int, error) {
	w.once.Do(func() { close(w.ready) })
	return len(data), nil
}

func startInteractiveLog(t *testing.T, store snapshotStore, options ...tea.ProgramOption) (*tea.Program, <-chan interactiveLogResult, context.Context) {
	t.Helper()
	open := func(*charmlog.Logger) (snapshotStore, func(), error) {
		return store, func() {}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	var program *tea.Program
	output := &interactiveLogOutput{ready: make(chan struct{})}
	done := make(chan interactiveLogResult, 1)
	options = append([]tea.ProgramOption{
		tea.WithContext(ctx),
		tea.WithInput(nil),
		tea.WithOutput(output),
		func(p *tea.Program) { program = p },
	}, options...)
	go func() {
		var stdout, stderr bytes.Buffer
		code := runLog([]string{"-file", fileName}, &stdout, &stderr, true, minimumInteractiveWidth(), testLogger, open, options...)
		done <- interactiveLogResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
	}()
	select {
	case <-output.ready:
		return program, done, ctx
	case <-ctx.Done():
		t.Fatal("interactive log did not start")
		return nil, nil, nil
	}
}

func waitForInteractiveLog(t *testing.T, done <-chan interactiveLogResult, ctx context.Context) interactiveLogResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		t.Fatal("interactive log did not exit")
		return interactiveLogResult{}
	}
}

type blockedHeadStore struct {
	*fakeSnapshotStore
	started chan context.Context
	release chan struct{}
}

func (s *blockedHeadStore) SetHead(ctx context.Context, _, _ string) error {
	s.started <- ctx
	<-s.release
	return ctx.Err()
}

func TestInteractiveLogQuitCancelsBlockedHeadMutation(t *testing.T) {
	tests := []struct {
		name string
		quit tea.Msg
	}{
		{name: "q", quit: tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}},
		{name: "ctrl+c", quit: tea.KeyMsg{Type: tea.KeyCtrlC}},
		{name: "narrow resize", quit: tea.WindowSizeMsg{Width: minimumInteractiveWidth() - 1}},
		{name: "program quit", quit: tea.QuitMsg{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &blockedHeadStore{
				fakeSnapshotStore: &fakeSnapshotStore{head: headTag, versionTags: testVersionTags()},
				started:           make(chan context.Context, 1),
				release:           make(chan struct{}),
			}
			defer close(store.release)

			p, done, ctx := startInteractiveLog(t, store)
			p.Send(tea.KeyMsg{Type: tea.KeyEnter})

			var mutationCtx context.Context
			select {
			case mutationCtx = <-store.started:
			case <-ctx.Done():
				t.Fatal("head operation did not start")
			}
			p.Send(tc.quit)
			result := waitForInteractiveLog(t, done, ctx)
			assert.Equal(t, 1, result.code)
			assert.Contains(t, result.stderr, "head operation outcome is unknown")
			assert.Empty(t, result.stdout, "do not fall back to a potentially stale head")
			assert.ErrorIs(t, mutationCtx.Err(), context.Canceled)
		})
	}
}

func TestNarrowWindowSizeMsgSwitchesToPlainFallback(t *testing.T) {
	m := Model{
		fileName:       fileName,
		headVersionTag: headTag,
		versionTags:    testVersionTags(),
	}
	m.table = m.refreshTableModel()

	updated, cmd := m.Update(tea.WindowSizeMsg{Width: minimumInteractiveWidth() - 1})
	require.NotNil(t, cmd)
	_, isQuit := cmd().(tea.QuitMsg)
	assert.True(t, isQuit, "narrow resize should quit the interactive UI for plain fallback")
	model, ok := updated.(Model)
	require.True(t, ok)
	assert.True(t, model.tooNarrow)
}
