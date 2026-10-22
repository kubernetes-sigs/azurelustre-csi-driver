/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMirrorSelectionHTTP(t *testing.T) {
	// The picker asks for the first 1 MiB to measure download speed without
	// fetching the whole index. A mirror that ignores the range sends the whole
	// index with HTTP 200. One that honors it returns HTTP 206, but a tiny
	// index still doesn't provide a full sample.
	index := make([]byte, 1<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "bytes=0-1048575", r.Header.Get("Range"), "probe for %s", r.URL.Path)
		content := index
		switch r.URL.Path {
		case "/range/index":
		case "/ignores-range/index":
			r.Header.Del("Range") // Keep the body the same size so only range handling differs.
		case "/short/index":
			content = index[:32]
		default:
			t.Errorf("unexpected mirror probe: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "index", time.Time{}, bytes.NewReader(content))
	}))
	t.Cleanup(server.Close)

	rangeMirror := server.URL + "/range/"
	ignoresRangeMirror := server.URL + "/ignores-range/"
	failedMirror := server.URL + "/previously-failed/"
	for _, test := range []struct {
		name, preferred, fallback, mirrorToSkip, expected string
	}{
		{
			name:      "a complete range response needs no fallback probe",
			preferred: rangeMirror,
			fallback:  server.URL + "/unneeded-fallback/",
			expected:  rangeMirror,
		},
		{
			name:      "try the fallback when the mirror sends the whole index instead of the requested sample",
			preferred: ignoresRangeMirror,
			fallback:  rangeMirror,
			expected:  rangeMirror,
		},
		{
			name:      "try the fallback when the index is too small to measure download speed",
			preferred: server.URL + "/short/",
			fallback:  rangeMirror,
			expected:  rangeMirror,
		},
		{
			name:         "skip the last failed mirror even if the alternate fails its probe",
			preferred:    failedMirror,
			fallback:     ignoresRangeMirror,
			mirrorToSkip: failedMirror,
			expected:     ignoresRangeMirror,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/bash", "-euc", `
type curl timeout >/dev/null
source ./useAzureAptMirror.sh
select_mirror index "$((SECONDS + 15))" "$MIRROR_TO_SKIP" "$PREFERRED" "$FALLBACK"`)
			cmd.Env = []string{
				"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "LC_ALL=C",
				"PREFERRED=" + test.preferred, "FALLBACK=" + test.fallback, "MIRROR_TO_SKIP=" + test.mirrorToSkip,
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			selected, err := cmd.Output()
			require.NoError(t, err, "%s", stderr.String())
			require.Equal(t, test.expected+"\n", string(selected), "%s", stderr.String())
		})
	}
}
