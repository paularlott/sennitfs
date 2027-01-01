// Command homebrew-formula writes the Homebrew formula for this version, with the
// checksums of the zips in bin.
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/paularlott/sennitfs/internal/version"
)

const formula = `class Sennit < Formula
	desc "Distributed filesystem with S3, NFS and a mount for Linux"
	homepage "https://github.com/{{ .Repo }}"
	license "{{ .License }}"
	version "{{ .Version }}"

	on_macos do
		on_arm do
			url "https://github.com/{{ .Repo }}/releases/download/v#{version}/sennit_darwin_arm64.zip"
			sha256 "{{ index .Sums "darwin_arm64" }}"
		end
		on_intel do
			url "https://github.com/{{ .Repo }}/releases/download/v#{version}/sennit_darwin_amd64.zip"
			sha256 "{{ index .Sums "darwin_amd64" }}"
		end
	end

	on_linux do
		on_arm do
			url "https://github.com/{{ .Repo }}/releases/download/v#{version}/sennit_linux_arm64.zip"
			sha256 "{{ index .Sums "linux_arm64" }}"
		end
		on_intel do
			url "https://github.com/{{ .Repo }}/releases/download/v#{version}/sennit_linux_amd64.zip"
			sha256 "{{ index .Sums "linux_amd64" }}"
		end
	end

	def install
		bin.install "sennit"
	end

	test do
		assert_match version.to_s, shell_output("#{bin}/sennit --version")
	end
end
`

func main() {
	bin := flag.String("bin", "bin", "folder with the zips")
	out := flag.String("out", "../homebrew-tap", "the tap's folder")
	repo := flag.String("repo", "paularlott/sennitfs", "GitHub repository with the releases")
	license := flag.String("license", "Apache-2.0", "SPDX name of the licence")
	flag.Parse()
	if err := run(*bin, *out, *repo, *license); err != nil {
		fmt.Fprintln(os.Stderr, "homebrew-formula:", err)
		os.Exit(1)
	}
}

// sameVersion runs the program in the zip for this machine, as the zips may be left
// from another version.
func sameVersion(b []byte) error {
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	from, err := z.Open("sennit")
	if err != nil {
		return err
	}
	defer from.Close()
	dir, err := os.MkdirTemp("", "sennit-formula")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	to, err := os.OpenFile(filepath.Join(dir, "sennit"), os.O_CREATE|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	if e := to.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	said, err := exec.Command(to.Name(), "--version").Output()
	if err != nil {
		return err
	}
	for _, w := range strings.Fields(string(said)) {
		if w == version.Version {
			return nil
		}
	}
	return fmt.Errorf("the zip has %q and not version %s: run task all first", strings.TrimSpace(string(said)), version.Version)
}

func run(bin, out, repo, license string) error {
	sums := map[string]string{}
	for _, p := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"} {
		b, err := os.ReadFile(filepath.Join(bin, "sennit_"+p+".zip"))
		if err != nil {
			return err
		}
		if p == runtime.GOOS+"_"+runtime.GOARCH {
			if err := sameVersion(b); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		}
		sums[p] = fmt.Sprintf("%x", sha256.Sum256(b))
	}
	if _, err := os.Stat(out); err != nil {
		return err // not made here, as then it isn't the tap
	}
	path := filepath.Join(out, "Formula", "sennit.rb")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data := map[string]any{"Repo": repo, "License": license, "Version": version.Version, "Sums": sums}
	if err := template.Must(template.New("").Parse(formula)).Execute(f, data); err != nil {
		return err
	}
	fmt.Println("Wrote", path)
	return f.Close()
}
