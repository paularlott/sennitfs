package meta

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// A mount that keeps changing a file in small steps has a journal for it: what it
// changes is on chunk servers, in order, before it is in the file. See
// docs/journals.md. What the masters have of it is here: whose it is, where, and
// up to which change it is in the file already.
//
//   - While a file has one, whoever else asks for the file or wants to change it
//     is refused with Journaled, and so is the mount itself, but for reading and
//     for saving what is in the journal. Nothing is changed then.
//   - The active master, which these come to, takes the journal in and does it
//     again: see package journal. It first seals it, which is an entry of the log.
//     From then on the mount can't save by it, and is told to forget what it had.
//
// So all changes of a file are in one order, whoever makes them.

// JournalID names a journal. Only the masters, the mount that has it and the
// chunk servers it is on know it: who knows it may add to it.
type JournalID [16]byte

func (id JournalID) String() string { return hex.EncodeToString(id[:]) }

// NewJournalID makes one that nobody can guess.
func NewJournalID() (id JournalID) { rand.Read(id[:]); return id }

// ParseJournalID is the opposite of String.
func ParseJournalID(s string) (id JournalID, ok bool) {
	b, err := hex.DecodeString(s)
	return id, err == nil && copy(id[:], b) == len(id) && len(b) == len(id)
}

// Journal is the record of a file's journal.
type Journal struct {
	Ino     uint64    `msgpack:"i"`
	ID      JournalID `msgpack:"d"`
	Session uint64    `msgpack:"s"` // that changes the file by it
	Servers []string  `msgpack:"v"` // each has all of it
	// Upto is the last change that is in the file.
	Upto   uint64 `msgpack:"u,omitempty"`
	Sealed bool   `msgpack:"e,omitempty"` // being taken in by the master
	At     int64  `msgpack:"a"`           // when it was begun
}

type (
	// OpenJournal is "journal-open". The active master chooses the servers and
	// makes the journal there first.
	OpenJournal struct {
		Ino     uint64    `msgpack:"i"`
		ID      JournalID `msgpack:"d"`
		Servers []string  `msgpack:"v"`
	} // JournalOpened
	JournalOpened struct {
		Inode   Inode     `msgpack:"i"`
		ID      JournalID `msgpack:"d"`
		Servers []Address `msgpack:"v"`
	}
	// CloseJournal is "journal-close": it isn't needed any more. That is done as
	// for all that a journal is in the way of.
	CloseJournal struct {
		Ino uint64    `msgpack:"i"`
		ID  JournalID `msgpack:"d"`
	}
	// SealJournal is "journal-seal", by the active master before it takes it in.
	SealJournal struct {
		Ino uint64    `msgpack:"i"`
		ID  JournalID `msgpack:"d"`
	} // Journal
	// JournalTaken is "journal-taken": all of it is in the file.
	JournalTaken struct {
		Ino uint64    `msgpack:"i"`
		ID  JournalID `msgpack:"d"`
	}
	// ByJournal says that a patch is of what is in a file's journal. All of a
	// save that is made in several patches have it, and the last one Upto.
	ByJournal struct {
		ID   JournalID `msgpack:"d"`
		Upto uint64    `msgpack:"u,omitempty"`
		// Taker is set by the active master, for a sealed one. After is then what
		// Upto has to be before: so one that isn't active any more can't put
		// earlier changes over later ones.
		Taker bool   `msgpack:"t,omitempty"`
		After uint64 `msgpack:"a,omitempty"`
	}
)

// Stuck is a file that can't be used, as its last changes can't be read.
type Stuck struct {
	Ino     uint64   `msgpack:"i"`
	Path    string   `msgpack:"p"`
	Servers []string `msgpack:"v"`
	Since   int64    `msgpack:"s"`
	Why     string   `msgpack:"w"`
}

// GiveUpJournal is "journal-give-up": the file is to be as it was last saved,
// without what is only in its journal. The active master does that.
type GiveUpJournal struct {
	Ino uint64 `msgpack:"i"`
}

func journalKey(ino uint64) []byte { return key(kJournal, be8(ino)) }

// journaled is passed up by panic, as unfilled is.
type journaled struct{ ino uint64 }

func (e journaled) refusal() *Error {
	return &Error{Code: Journaled, Text: "a file has a journal", Ino: e.ino}
}

func (t *tx) journal(ino uint64) (*Journal, bool) {
	if t.info.Journals == 0 {
		return nil, false
	}
	return load[Journal](t, journalKey(ino))
}

// free is to be called before a file is looked at by a command.
func (t *tx) free(ino uint64) {
	if _, ok := t.journal(ino); ok {
		panic(journaled{ino})
	}
}

// asker is who a query is for. Without one nothing is in its way.
type asker struct {
	session uint64
	journal JournalID // of the master that takes this one in
}

// shows is to be called before a query's answer has a file.
func (t *tx) shows(ino uint64) {
	if t.asker == nil {
		return
	}
	j, ok := t.journal(ino)
	if !ok || j.Sealed && t.asker.journal == j.ID || !j.Sealed && t.asker.session != 0 && t.asker.session == j.Session {
		return
	}
	panic(journaled{ino})
}

func openJournal(t *tx, r *OpenJournal) (any, *Error) {
	i, err := t.file(r.Ino)
	if err != nil {
		return nil, err
	}
	t.guard(i)
	t.free(r.Ino)
	if err := t.retained(i); err != nil {
		return nil, err
	}
	if i.Unlinked != 0 || t.sess == 0 || len(r.Servers) == 0 || r.ID == (JournalID{}) {
		return nil, errf(Invalid, "journal")
	}
	if i.Mode&06000 != 0 { // which a write by who isn't root takes away
		return nil, errf(Invalid, "a file with setuid or setgid gets no journal")
	}
	out := &JournalOpened{Inode: *i, ID: r.ID}
	for _, id := range r.Servers {
		s, ok := load[Server](t, key(kServer, []byte(id)))
		if !ok {
			return nil, errf(Unavailable, "chunk server %s", id)
		}
		out.Servers = append(out.Servers, Address{ID: id, Addr: s.Addr})
	}
	t.info.Journals++
	t.save(journalKey(r.Ino), &Journal{Ino: r.Ino, ID: r.ID, Session: t.sess, Servers: r.Servers, At: t.now})
	t.in(i.Bucket)
	t.saveInode(i) // as it is: so all others forget it, and have to ask
	return out, nil
}

// closeJournal is only carried out when there is none any more: before, it is
// refused as all else is.
func closeJournal(t *tx, r *CloseJournal) (any, *Error) {
	if j, ok := t.journal(r.Ino); ok && j.ID == r.ID {
		t.free(r.Ino)
	}
	return nil, nil
}

func sealJournal(t *tx, r *SealJournal) (any, *Error) {
	j, ok := t.journal(r.Ino)
	if !ok || j.ID != r.ID {
		return nil, errf(JournalGone, "file %d", r.Ino)
	}
	t.seal(j)
	return j, nil
}

func (t *tx) seal(j *Journal) {
	if j.Sealed {
		return
	}
	j.Sealed = true
	t.save(journalKey(j.Ino), j)
	if i, ok := t.inode(j.Ino); ok {
		t.in(i.Bucket)
		t.saveInode(i) // as it is: the owner knew more, and now has to ask as well
	}
	t.held = append(t.held, journalKey(j.Ino))
}

// sealAll is for a session that ends, before anybody else gets its locks.
func (t *tx) sealAll(session uint64) {
	if t.info.Journals == 0 {
		return
	}
	var l []*Journal
	t.scan(key(kJournal), nil, true, func(_, v []byte) bool {
		if j := unpack[Journal](v); j.Session == session {
			l = append(l, j)
		}
		return true
	})
	for _, j := range l {
		t.seal(j)
	}
}

func journalTaken(t *tx, r *JournalTaken) (any, *Error) {
	j, ok := t.journal(r.Ino)
	if !ok || j.ID != r.ID {
		return nil, nil // done before
	}
	if !j.Sealed {
		return nil, errf(Invalid, "the journal of file %d isn't sealed", r.Ino)
	}
	t.info.Journals--
	t.del(journalKey(r.Ino))
	return nil, nil
}

// by sees whether a patch may be made: by the file's journal, or without one.
func (t *tx) by(ino uint64, by *ByJournal) *Error {
	if by == nil {
		t.free(ino)
		return nil
	}
	t.taking = by.Taker
	j, ok := t.journal(ino)
	if !ok || j.ID != by.ID || j.Sealed != by.Taker || by.Taker && j.Upto != by.After {
		return &Error{Code: JournalGone, Text: fmt.Sprintf("file %d", ino), Ino: ino}
	}
	if by.Upto > j.Upto {
		j.Upto = by.Upto
		t.save(journalKey(ino), j)
	}
	return nil
}

// Journals returns all there are.
func (v *View) Journals() []*Journal {
	if v.t.info.Journals == 0 {
		return nil
	}
	return all[Journal](v, kJournal)
}

func (v *View) Journal(ino uint64) (*Journal, bool) { return v.t.journal(ino) }

// freeWithin is free for all files in a folder and below, which is to be copied.
func (t *tx) freeWithin(dir uint64) {
	if t.info.Journals == 0 {
		return
	}
	v := &View{t}
	for _, j := range v.Journals() {
		i, ok := t.inode(j.Ino)
		if !ok {
			continue
		}
		in := []uint64{i.Parent}
		if i.Links > 0 {
			t.scan(key(kLink, be8(j.Ino)), nil, false, func(k, _ []byte) bool { in = append(in, be8u(k[9:])); return true })
		}
		if len(v.Within(dir, in)) > 0 {
			t.free(j.Ino)
		}
	}
}
