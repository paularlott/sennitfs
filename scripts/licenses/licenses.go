// Command licenses writes the full licence texts of all that is in the binaries,
// which has to go with them. It fails if one is missing.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const own = "github.com/paularlott/sennitfs"

// What isn't a Go module, or is a copy in this repository.
var others = []struct{ name, file string }{
	{"Alpine.js 3.17.6, in the web UI", "web/ALPINE-LICENSE"},
	{"Redoc 3.4.1, in the web UI's API reference", "web/REDOC-LICENSE"},
}

type module struct {
	Path, Version, Dir string
	Replace            *module
}

func main() {
	out := flag.String("out", "bin/THIRD_PARTY_LICENSES.txt", "file to write")
	platforms := flag.String("platforms", "linux/amd64 linux/arm64 darwin/amd64 darwin/arm64", "what is built, with spaces between")
	flag.Parse()
	if err := run(*out, strings.Fields(*platforms)); err != nil {
		fmt.Fprintln(os.Stderr, "licenses:", err)
		os.Exit(1)
	}
}

func run(out string, platforms []string) error {
	mods := map[string]*module{}
	for _, p := range platforms {
		goos, arch, _ := strings.Cut(p, "/")
		if err := list(goos, arch, mods); err != nil {
			return err
		}
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "What SennitFS's binaries contain besides its own code, with the licences.\n")
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return err
	}
	if err := add(&b, "Go, its standard library and runtime", filepath.Join(strings.TrimSpace(string(goroot)), "LICENSE")); err != nil {
		return err
	}
	for _, o := range others {
		if err := add(&b, o.name, o.file); err != nil {
			return err
		}
	}
	var missing []string
	paths := make([]string, 0, len(mods))
	for p := range mods {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		m := mods[p]
		files, err := texts(m.Dir)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			missing = append(missing, p)
			continue
		}
		if err := add(&b, strings.TrimSpace(p+" "+m.Version), files...); err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("no licence found in %s", strings.Join(missing, ", "))
	}
	if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
		return err
	}
	fmt.Printf("%s: %d modules\n", out, len(paths))
	return os.WriteFile(out, b.Bytes(), 0644)
}

// list adds the modules that the binary for a platform has something of.
func list(goos, arch string, to map[string]*module) error {
	c := exec.Command("go", "list", "-deps", "-json=Module", "./cmd/sennit")
	c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+arch)
	c.Stderr = os.Stderr
	b, err := c.Output()
	if err != nil {
		return err
	}
	for d := json.NewDecoder(bytes.NewReader(b)); ; {
		var p struct{ Module *module }
		if err := d.Decode(&p); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if m := p.Module; m != nil && m.Path != own {
			if m.Replace != nil {
				m.Dir = m.Replace.Dir
				m.Version += " (changed, in " + strings.TrimPrefix(m.Replace.Path, "./") + ")"
			}
			to[m.Path] = m
		}
	}
}

var isText = regexp.MustCompile(`(?i)^(licen[sc]e|copying|notice|copyright|patents)([.\-_].*)?$`)

func texts(dir string) (l []string, err error) {
	names, err := os.ReadDir(dir)
	licence := false
	for _, n := range names {
		if !n.IsDir() && isText.MatchString(n.Name()) && !strings.HasSuffix(n.Name(), ".go") {
			l = append(l, filepath.Join(dir, n.Name()))
			c := strings.ToLower(n.Name())
			licence = licence || strings.HasPrefix(c, "licen") || strings.HasPrefix(c, "copying")
		}
	}
	if !licence {
		return nil, err
	}
	return l, err
}

func add(b *bytes.Buffer, name string, files ...string) error {
	fmt.Fprintf(b, "\n%s\n%s\n", strings.Repeat("=", 78), name)
	for _, f := range files {
		t, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "%s\n\n%s\n", strings.Repeat("-", 78), bytes.TrimSpace(bytes.ReplaceAll(t, []byte("\r\n"), []byte("\n"))))
	}
	return nil
}
