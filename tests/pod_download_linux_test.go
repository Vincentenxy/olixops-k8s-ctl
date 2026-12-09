//go:build linux

package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPodDownloadWithoutTar(t *testing.T) {
	tools := t.TempDir()
	for _, name := range []string{"cat", "stat"} {
		binary, err := exec.LookPath(name)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(binary, filepath.Join(tools, name)))
	}
	server, token, otherToken := podDownloadServer(t, downloadStreamFunc(func(ctx context.Context, argv []string, stdout, stderr io.Writer) error {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = []string{"PATH=" + tools}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		return cmd.Run()
	}))

	dir := t.TempDir()
	logFile := filepath.Join(dir, "file with spaces.log")
	payload := bytes.Repeat([]byte{0, 255, '\n', '\r', 1, 2, 3}, 115621)[:809342]
	require.NoError(t, os.WriteFile(logFile, payload, 0600))
	link := filepath.Join(dir, "configmap-link")
	require.NoError(t, os.Symlink(logFile, link))
	empty := filepath.Join(dir, "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0600))
	fifo := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0600))
	fifoLink := filepath.Join(dir, "fifo-link")
	require.NoError(t, os.Symlink(fifo, fifoLink))
	unreadable := filepath.Join(dir, "unreadable")
	require.NoError(t, os.WriteFile(unreadable, []byte("protected file"), 0000))

	for _, tc := range []struct {
		path string
		want []byte
	}{
		{logFile, payload},
		{link, payload},
		{empty, nil},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			ticket := prepareDownload(t, server.URL, token, tc.path)
			res, _, err := postDownload(t, server.URL, ticket, "")
			require.NoError(t, err)
			require.Equal(t, http.StatusUnauthorized, res.StatusCode)
			res, _, err = postDownload(t, server.URL, ticket, otherToken)
			require.NoError(t, err)
			require.Equal(t, http.StatusNotFound, res.StatusCode)
			res, body, err := postDownload(t, server.URL, ticket, token)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.Equal(t, "application/octet-stream", res.Header.Get("Content-Type"))
			require.Contains(t, res.Header.Get("Content-Disposition"), filepath.Base(tc.path))
			require.Len(t, body, len(tc.want))
			require.Equal(t, sha256.Sum256(tc.want), sha256.Sum256(body))
			res, _, err = postDownload(t, server.URL, ticket, token)
			require.NoError(t, err)
			require.Equal(t, http.StatusNotFound, res.StatusCode)
		})
	}

	for _, tc := range []struct {
		path    string
		message string
	}{
		{filepath.Join(dir, "missing"), "does not exist"},
		{dir, "requires a regular file"},
		{fifo, "requires a regular file"},
		{fifoLink, "requires a regular file"},
		{unreadable, "could not be opened for reading"},
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			if tc.path == unreadable && os.Geteuid() == 0 {
				t.Skip("root can read a mode 000 file")
			}
			ticket := prepareDownload(t, server.URL, token, tc.path)
			res, body, err := postDownload(t, server.URL, ticket, token)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
			require.Contains(t, res.Header.Get("Content-Type"), "application/json")
			require.Contains(t, string(body), tc.message)
		})
	}
}

func TestPodDownloadUsesOpenedFileAfterPathReplacement(t *testing.T) {
	stat, err := exec.LookPath("stat")
	require.NoError(t, err)
	mv, err := exec.LookPath("mv")
	require.NoError(t, err)
	dir := t.TempDir()
	file, replacement := filepath.Join(dir, "file"), filepath.Join(dir, "replacement")
	require.NoError(t, os.WriteFile(file, []byte("original bytes"), 0600))
	require.NoError(t, os.WriteFile(replacement, []byte("replaced"), 0600))
	// stat is called after the shell opens the file. Replace its path before stat runs.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(`#!/bin/sh
"$TEST_MV" "$TEST_REPLACEMENT" "$TEST_FILE" || exit 1
exec "$TEST_STAT" "$@"
`), 0700))
	server, token, _ := podDownloadServer(t, downloadStreamFunc(func(ctx context.Context, argv []string, stdout, stderr io.Writer) error {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TEST_MV=" + mv, "TEST_STAT=" + stat,
			"TEST_FILE=" + file, "TEST_REPLACEMENT=" + replacement,
		}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		return cmd.Run()
	}))
	ticket := prepareDownload(t, server.URL, token, file)
	res, body, err := postDownload(t, server.URL, ticket, token)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "original bytes", string(body))
	current, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "replaced", string(current))
}
