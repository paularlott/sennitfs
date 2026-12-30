package wire

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const passTime = 2 * time.Second

// NewPasser gives out what open returns. Its socket has no file, only a name in
// the network namespace, and nobody can use it from another one.
func NewPasser(open func(name string) (*os.File, error), log *slog.Logger) *Passer {
	p := newPasser()
	socket := "@sennit-" + rand.Text()
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: socket, Net: "unixpacket"})
	if err != nil {
		log.Warn("clients on this machine can't read chunks directly", "error", err)
		return p
	}
	p.Socket, p.close = socket, func() { l.Close() }
	go func() {
		for {
			c, err := l.AcceptUnix()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(100 * time.Millisecond) // too many files open
				continue
			}
			go func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(passTime))
				if err := p.pass(c, open); err != nil {
					log.Debug("a file wasn't given", "error", err)
				}
			}()
		}
	}()
	return p
}

func (p *Passer) pass(c *net.UnixConn, open func(string) (*os.File, error)) error {
	b := make([]byte, 1024)
	n, err := c.Read(b)
	if err != nil {
		return err
	}
	name, cluster, ok := p.check(b[:n])
	if !ok {
		return errors.New("not a good ticket")
	}
	if err := mayOpen(c, cluster); err != nil {
		return err
	}
	f, err := open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, err = c.WriteMsgUnix([]byte{1}, unix.UnixRights(int(f.Fd())), nil)
	return err
}

// mayOpen says whether who is at the other end could open the files anyway: as
// root or the same user, and if it doesn't have the cluster key, with the same
// file systems. Root in a container that has only the network of this machine
// can't.
func mayOpen(c *net.UnixConn, cluster bool) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var u *unix.Ucred
	var e error
	if err := raw.Control(func(fd uintptr) { u, e = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil || e != nil {
		return errors.Join(err, e)
	}
	if u.Uid != 0 && int(u.Uid) != os.Geteuid() {
		return fmt.Errorf("it is user %d", u.Uid)
	}
	if cluster {
		return nil
	}
	mine, err1 := os.Readlink("/proc/self/ns/mnt")
	its, err2 := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", u.Pid))
	if err1 != nil || err2 != nil || mine != its {
		return errors.New("it has other file systems, and not the cluster key")
	}
	return nil
}

func takeFile(ctx context.Context, socket string, ticket []byte) (*os.File, error) {
	if socket == "" {
		return nil, errors.ErrUnsupported
	}
	d := net.Dialer{Timeout: passTime}
	x, err := d.DialContext(ctx, "unixpacket", socket)
	if err != nil {
		return nil, err
	}
	c := x.(*net.UnixConn)
	defer c.Close()
	c.SetDeadline(time.Now().Add(passTime))
	if _, err := c.Write(ticket); err != nil {
		return nil, err
	}
	b, oob := make([]byte, 8), make([]byte, unix.CmsgSpace(4))
	_, n, _, _, err := c.ReadMsgUnix(b, oob)
	if err != nil {
		return nil, err
	}
	l, err := unix.ParseSocketControlMessage(oob[:n])
	if err != nil || len(l) != 1 {
		return nil, errors.Join(err, errors.New("no file was given"))
	}
	fds, err := unix.ParseUnixRights(&l[0])
	if err != nil || len(fds) != 1 {
		return nil, errors.Join(err, errors.New("no file was given"))
	}
	unix.CloseOnExec(fds[0])
	return os.NewFile(uintptr(fds[0]), "a pack"), nil
}
