// Command redoc makes the copy of Redoc that shows the API's description at
// /apidocs/: from redoc.standalone.js of the npm package, with every address it
// would load something from taken out, compressed. See the task "redoc".
package main

import (
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"os"
	"strings"
)

// outside is what Redoc would ask others for, and what it gets instead. If a new
// Redoc has other addresses this fails, so that somebody looks.
var outside = [][2]string{
	{"https://cdn.redoc.ly/redoc/logo-mini-full.svg", "data:,"},
	{"https://cdn.redoc.ly/redoc/logo-mini.svg", "data:,"},
	{"https://cdn.redocly.com/icons/fa/7.0.0", "data:,"},
	{"https://cdn.redocly.com/icons/code/5.24.0", "data:,"},
	{"https://otel.cloud.redocly.com/v1/traces", "data:,"},
}

func main() {
	in := flag.String("in", "", "redoc.standalone.js")
	out := flag.String("out", "internal/ui/assets/apidocs/redoc.js.gz", "where to write it")
	flag.Parse()
	if err := run(*in, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	b, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	s := string(b)
	for _, o := range outside {
		if !strings.Contains(s, o[0]) {
			return fmt.Errorf("this Redoc doesn't have %s any more: look at what it loads, and change scripts/redoc", o[0])
		}
		s = strings.ReplaceAll(s, o[0], o[1])
	}
	for _, host := range []string{"cdn.redoc", "otel.cloud"} {
		if strings.Contains(s, host) {
			return fmt.Errorf("this Redoc has another address at %s: change scripts/redoc", host)
		}
	}
	var z bytes.Buffer
	w, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
	if _, err := w.Write([]byte(s)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return os.WriteFile(out, z.Bytes(), 0o644)
}
