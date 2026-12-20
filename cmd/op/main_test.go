package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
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
	fileName  = "myfile.txt"
	timestamp = "2026-12-20 10:11:12.000"
)

var testLogger = charmlog.NewWithOptions(io.Discard, charmlog.Options{})

type fakeVersionStore struct {
	versions      []sqlc.Version
	head          string
	requestedFile string
}

func (f *fakeVersionStore) GetFileVersions(_ context.Context, filename string) ([]sqlc.Version, error) {
	f.requestedFile = filename
	return f.versions, nil
}

func (f *fakeVersionStore) GetHead(context.Context, string) (string, error) {
	return f.head, nil
}

func (f *fakeVersionStore) SetHead(context.Context, string, string) error {
	return nil
}

func (f *fakeVersionStore) DeleteHead(context.Context, string) error {
	return nil
}

func testVersions() []sqlc.Version {
	created := sql.NullTime{
		Time:  time.Date(2026, 12, 20, 10, 11, 12, 0, time.UTC),
		Valid: true,
	}
	return []sqlc.Version{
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
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openCalls := 0
			open := func(*charmlog.Logger) (versionStore, func(), error) {
				openCalls++
				return &fakeVersionStore{}, func() {}, nil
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

func TestPlainModePrintsFullVersionTags(t *testing.T) {
	store := &fakeVersionStore{versions: testVersions(), head: headTag}
	open := func(*charmlog.Logger) (versionStore, func(), error) {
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
	assert.Contains(t, headLine, "<---", "head version should be marked")
	assert.NotContains(t, olderLine, "<---", "non-head version should not be marked")
}

func TestNonTTYOutputFallsBackToPlainMode(t *testing.T) {
	store := &fakeVersionStore{versions: testVersions(), head: headTag}
	open := func(*charmlog.Logger) (versionStore, func(), error) {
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
			store := &fakeVersionStore{}
			openCalls := 0
			open := func(*charmlog.Logger) (versionStore, func(), error) {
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
	store := &fakeVersionStore{versions: testVersions(), head: headTag}
	open := func(*charmlog.Logger) (versionStore, func(), error) {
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
		fileName:    fileName,
		headVersion: headTag,
		versions:    testVersions(),
	}
	m.table = m.refreshTableModel()

	view := m.View()
	assert.Contains(t, view, headTag, "interactive table must not truncate the head tag")
	assert.Contains(t, view, olderTag, "interactive table must not truncate older tags")
	assert.NotContains(t, view, "…", "interactive table should not truncate version tags")
	assert.GreaterOrEqual(t, m.table.Columns()[0].Width, len(headTag))

	maxLineWidth := 0
	for _, line := range strings.Split(view, "\n") {
		if width := lipgloss.Width(line); width > maxLineWidth {
			maxLineWidth = width
		}
	}
	assert.Equal(t, minimumInteractiveWidth(), maxLineWidth, "minimum terminal width must match rendered table width")
}

func TestNarrowWindowSizeMsgSwitchesToPlainFallback(t *testing.T) {
	m := Model{
		fileName:    fileName,
		headVersion: headTag,
		versions:    testVersions(),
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
