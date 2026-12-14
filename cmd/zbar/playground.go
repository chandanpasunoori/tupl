package main

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/chandanpasunoori/zbar/internal/playground"
	engine "github.com/chandanpasunoori/zbar/site/engine/playground"
)

const playgroundUsage = `Usage: zbar playground [--addr HOST:PORT] [file.yaml]

Serves the browser playground from this binary on --addr (default
127.0.0.1:0, a free port on this machine only), and prints its address.
With a validation file, the address opens the playground with the file's
schema, relationships and assertions, carried after the # as a share link
carries them: they never reach the server. Ctrl-C stops it.

It needs a zbar built with the playground (make zbar); others exit 2.
`

// playgroundHandler is playground.Handler; tests replace it, so that the
// command is tested in a build without the playground too.
var playgroundHandler = playground.Handler

// stateCap is the most state a share link may carry, inflated, as the
// playground reads it.
const stateCap = 1 << 20

func cmdPlayground(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flags("playground", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, playgroundUsage) }
	addr := fs.String("addr", "127.0.0.1:0", "")
	pos, err := parseAnywhere(fs, args)
	if err != nil || len(pos) > 1 {
		fmt.Fprint(stderr, playgroundUsage)
		return 2
	}
	h, err := playgroundHandler()
	if err != nil {
		fmt.Fprintln(stderr, "zbar:", err)
		return 2
	}
	frag := ""
	if len(pos) == 1 {
		text, err := os.ReadFile(pos[0])
		if err != nil {
			fmt.Fprintln(stderr, "zbar:", err)
			return 2
		}
		if frag, err = shareFragment(string(text)); err != nil {
			fmt.Fprintf(stderr, "zbar: %s: %v\n", pos[0], err)
			return 2
		}
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintln(stderr, "zbar:", err)
		return 1
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	fmt.Fprintf(stdout, "http://%s/%s\n", ln.Addr(), frag)
	select {
	case err := <-done:
		fmt.Fprintln(stderr, "zbar:", err)
		return 1
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shut); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(stderr, "zbar:", err)
		return 1
	}
	return 0
}

// shareFragment reads a validation file into the fragment of a share link:
// "#s=", then the state as JSON, deflated (raw) and in unpadded base64url,
// as the playground's share.ts writes it.
func shareFragment(text string) (string, error) {
	im := engine.ImportYAML(text)
	if im.Error != "" {
		return "", errors.New(im.Error)
	}
	state, err := json.Marshal(map[string]any{
		"v": 1, "schema": im.Schema, "relationships": im.Relationships, "assertions": im.Assertions,
		"resource": "", "permission": "", "subject": "",
	})
	if err != nil {
		return "", err
	}
	if len(state) > stateCap {
		return "", fmt.Errorf("the playground's state would be %d bytes; a link holds at most %d", len(state), stateCap)
	}
	var b bytes.Buffer
	z, err := flate.NewWriter(&b, flate.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := z.Write(state); err != nil {
		return "", err
	}
	if err := z.Close(); err != nil {
		return "", err
	}
	return "#s=" + base64.RawURLEncoding.EncodeToString(b.Bytes()), nil
}
