// Command homebrew-formula writes the Homebrew formula for this version, with the
// checksums of the zips in bin.
package main

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"text/template"

	"github.com/paularlott/sennit/internal/version"
)

const formula = `class Sennit < Formula
	desc "Distributed filesystem with S3, NFS and a mount for Linux"
	homepage "https://github.com/{{ .Repo }}"
	{{- if .License }}
	license "{{ .License }}"
	{{- end }}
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
	repo := flag.String("repo", "paularlott/sennit", "GitHub repository with the releases")
	license := flag.String("license", "", "SPDX name of the licence")
	flag.Parse()
	if err := run(*bin, *out, *repo, *license); err != nil {
		fmt.Fprintln(os.Stderr, "homebrew-formula:", err)
		os.Exit(1)
	}
}

func run(bin, out, repo, license string) error {
	sums := map[string]string{}
	for _, p := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"} {
		b, err := os.ReadFile(filepath.Join(bin, "sennit_"+p+".zip"))
		if err != nil {
			return err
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
