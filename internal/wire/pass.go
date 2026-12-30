package wire

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"time"
)

// Passer gives open files to other processes of this machine that show a ticket.
type Passer struct {
	Socket string // "" where that can't be done
	secret [32]byte
	close  func()
}

const (
	ticketFor  = 10 * time.Second
	ticketData = 8 + 1 // until when, and whether the cluster key was used
	ticketSize = ticketData + sha256.Size
)

func newPasser() *Passer {
	p := &Passer{}
	rand.Read(p.secret[:])
	return p
}

func (p *Passer) sign(b []byte) []byte {
	m := hmac.New(sha256.New, p.secret[:])
	m.Write(b)
	return m.Sum(b)
}

// Ticket is for the file that open knows by name.
func (p *Passer) Ticket(who *Identity, name string) []byte {
	b := binary.BigEndian.AppendUint64(make([]byte, 0, ticketSize+len(name)), uint64(time.Now().Add(ticketFor).UnixNano()))
	if who != nil && who.Cluster {
		b = append(b, 1)
	} else {
		b = append(b, 0)
	}
	b = append(b, name...)
	return p.sign(b)
}

// check returns what a ticket is for, and whether its holder has the cluster key.
func (p *Passer) check(t []byte) (name string, cluster, ok bool) {
	n := len(t) - sha256.Size
	if n < ticketData || !hmac.Equal(p.sign(append([]byte(nil), t[:n]...)), t) ||
		time.Now().UnixNano() > int64(binary.BigEndian.Uint64(t)) {
		return "", false, false
	}
	return string(t[ticketData:n]), t[8] == 1, true
}

func (p *Passer) Close() {
	if p.close != nil {
		p.close()
	}
}
