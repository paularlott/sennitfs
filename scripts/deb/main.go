// Command deb puts a Linux binary into a Debian package, with what is in
// packaging/deb. A package is an archive with two others in it, so this needs no
// tool of Debian's and works on a Mac too.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/version"
)

const from = "packaging/deb"

func main() {
	arch := flag.String("arch", "amd64", "amd64 or arm64")
	binary := flag.String("binary", "", "the program for that")
	licenses := flag.String("licenses", "bin/THIRD_PARTY_LICENSES.txt", "the licences of what is in it")
	revision := flag.String("revision", "1", "raised for another package of the same version")
	date := flag.Int64("date", 0, "time of all files, in seconds since 1970")
	out := flag.String("out", "bin", "folder to write it to")
	flag.Parse()
	if err := run(*arch, *binary, *licenses, version.Version+"-"+*revision, time.Unix(*date, 0), *out); err != nil {
		fmt.Fprintln(os.Stderr, "deb:", err)
		os.Exit(1)
	}
}

// pack is a compressed archive that is being made.
type pack struct {
	buf  bytes.Buffer
	gz   *gzip.Writer
	tar  *tar.Writer
	at   time.Time
	dirs map[string]bool
	sums strings.Builder
	size int64
	err  error
}

func newPack(at time.Time) *pack {
	p := &pack{at: at, dirs: map[string]bool{}}
	p.gz, _ = gzip.NewWriterLevel(&p.buf, gzip.BestCompression)
	p.tar = tar.NewWriter(p.gz)
	return p
}

func (p *pack) dir(name string) {
	if p.dirs[name] {
		return
	}
	if name != "." {
		p.dir(path.Dir(name))
	}
	p.dirs[name] = true
	p.err = errors.Join(p.err, p.tar.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "./" + strings.TrimPrefix(name+"/", "./"), Mode: 0o755, ModTime: p.at, Uname: "root", Gname: "root", Format: tar.FormatGNU}))
}

func (p *pack) add(name string, mode int64, b []byte) {
	p.dir(path.Dir(name))
	err := p.tar.WriteHeader(&tar.Header{Name: "./" + name, Mode: mode, Size: int64(len(b)), ModTime: p.at, Uname: "root", Gname: "root", Format: tar.FormatGNU})
	_, err2 := p.tar.Write(b)
	p.err = errors.Join(p.err, err, err2)
	fmt.Fprintf(&p.sums, "%x  %s\n", md5.Sum(b), name)
	p.size += int64(len(b))
}

func (p *pack) done() ([]byte, error) {
	err := errors.Join(p.err, p.tar.Close(), p.gz.Close())
	return p.buf.Bytes(), err
}

func run(arch, binary, licenses, ver string, at time.Time, out string) error {
	var failed error
	read := func(name string) []byte {
		b, err := os.ReadFile(name)
		failed = errors.Join(failed, err)
		return b
	}
	here := func(name string) []byte { return read(filepath.Join(from, name)) }

	data := newPack(at)
	data.add("usr/bin/sennit", 0o755, read(binary))
	for _, f := range []string{"sennitfs.service", "sennitfs-mount@.service"} {
		data.add("usr/lib/systemd/system/"+f, 0o644, here(f))
	}
	const restart = "etc/needrestart/conf.d/sennitfs.conf"
	data.add(restart, 0o644, here("needrestart.conf"))
	const doc = "usr/share/doc/sennitfs/"
	data.add(doc+"copyright", 0o644, bytes.Join([][]byte{[]byte("SennitFS, https://github.com/paularlott/sennitfs"), read("NOTICE.md"), read("LICENSE.txt"), read(licenses)}, []byte("\n\n")))
	data.add(doc+"examples/sennit.toml", 0o644, here("sennit.toml"))

	control := newPack(at)
	control.add("control", 0o644, fmt.Appendf(nil, `Package: sennitfs
Version: %s
Architecture: %s
Maintainer: Paul Arlott <paularlott@users.noreply.github.com>
Installed-Size: %d
Depends: init-system-helpers, passwd
Recommends: ca-certificates
Section: net
Priority: optional
Homepage: https://github.com/paularlott/sennitfs
Description: distributed filesystem with S3, NFS and a mount
 SennitFS keeps files on the disks of several machines, so that any one of them
 can fail. This is all of it in one program: the servers, the mount and the
 commands to look after a cluster.
`, ver, arch, data.size/1024))
	control.add("md5sums", 0o644, []byte(data.sums.String()))
	control.add("conffiles", 0o644, []byte("/"+restart+"\n"))
	for _, f := range []string{"preinst", "postinst", "prerm", "postrm"} {
		control.add(f, 0o755, bytes.ReplaceAll(here(f), []byte("@VERSION@"), []byte(ver)))
	}
	if failed != nil {
		return failed
	}
	c, err := control.done()
	if err != nil {
		return err
	}
	d, err := data.done()
	if err != nil {
		return err
	}
	b := []byte("!<arch>\n")
	for _, f := range []struct {
		name string
		b    []byte
	}{{"debian-binary", []byte("2.0\n")}, {"control.tar.gz", c}, {"data.tar.gz", d}} {
		b = fmt.Appendf(b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", f.name, at.Unix(), 0, 0, "100644", len(f.b))
		if b = append(b, f.b...); len(f.b)%2 == 1 {
			b = append(b, '\n')
		}
	}
	name := filepath.Join(out, fmt.Sprintf("sennitfs_%s_%s.deb", ver, arch))
	if err := os.WriteFile(name, b, 0o644); err != nil {
		return err
	}
	fmt.Printf("%s, %d MB\n", name, len(b)>>20)
	return nil
}
