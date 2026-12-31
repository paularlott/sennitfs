package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// Message is what is told at once.
type Message struct {
	From             string // the master that sends it
	At               int64
	New, Over, Still []Entry
	Test             bool
}

// Way is one way of telling.
type Way interface {
	Name() string
	// Send returns once the other side has taken the message. Its errors have no
	// secrets in them.
	Send(ctx context.Context, m *Message) error
}

// Subject says it in one line.
func (m *Message) Subject() string {
	one := func(l []Entry) string { return strings.TrimSuffix(l[0].Text, ".") }
	what := func(l []Entry) string {
		bad := 0
		for _, e := range l {
			if e.Level == meta.AlertBad {
				bad++
			}
		}
		switch {
		case bad == 0:
			return plural(uint64(len(l)), "warning", "warnings")
		case bad == len(l):
			return plural(uint64(bad), "problem", "problems")
		}
		return plural(uint64(bad), "problem", "problems") + " and " + plural(uint64(len(l)-bad), "warning", "warnings")
	}
	s := ""
	switch {
	case m.Test:
		s = "a test, nothing is wrong"
	case len(m.New) == 1:
		s = one(m.New)
	case len(m.New) > 1:
		s = what(m.New)
	case len(m.Over) > 0 && len(m.Still) == 0:
		s = "all is well again"
	case len(m.Over) == 1:
		s = "over: " + one(m.Over)
	case len(m.Over) > 1:
		s = "over: " + what(m.Over)
	default:
		s = "still " + what(m.Still)
	}
	if r := []rune(s); len(r) > 150 {
		s = string(r[:150]) + "..."
	}
	return "SennitFS: " + s
}

// lines is how many things are named of each kind.
const lines = 40

// Text is the whole message, to be read.
func (m *Message) Text() string {
	var b strings.Builder
	at := func(ns int64) string { return time.Unix(0, ns).Format("2006-01-02 15:04") }
	part := func(title string, l []Entry, line func(*Entry) string) {
		if len(l) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s\n", title)
		for i := range l {
			if i == lines {
				fmt.Fprintf(&b, "- and %d more\n", len(l)-i)
				break
			}
			fmt.Fprintf(&b, "- %s\n", line(&l[i]))
		}
		b.WriteByte('\n')
	}
	if m.Test {
		b.WriteString("This is a test. Messages about problems of the cluster will come this way.\n\n")
	}
	since := func(e *Entry) string {
		return fmt.Sprintf("%s: %s Since %s.", word(e.Level), clean(e.Text), at(e.Since))
	}
	part("New:", m.New, since)
	part("Over:", m.Over, func(e *Entry) string {
		return fmt.Sprintf("%s It was so from %s to %s.", clean(e.Text), at(e.Since), at(e.Gone))
	})
	part("Still so:", m.Still, since)
	fmt.Fprintf(&b, "Sent by master %s, %s. \"sennit status\" shows more.\n", m.From, time.Unix(0, m.At).Format("2006-01-02 15:04 MST"))
	return b.String()
}

func word(level string) string {
	if level == meta.AlertBad {
		return "Problem"
	}
	return "Warning"
}

// clean keeps a text on one line, whatever a disk's error or a name has in it.
func clean(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }), " ")
	if s != "" && !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// JSON is the message for programs. Text is there for chats that show that
// field.
func (m *Message) JSON() []byte {
	type item struct {
		Key   string     `json:"key"`
		Kind  string     `json:"kind"`
		Level string     `json:"level"`
		Text  string     `json:"text"`
		Since time.Time  `json:"since"`
		Until *time.Time `json:"until,omitempty"`
	}
	at := func(ns int64) time.Time { return time.Unix(0, ns).UTC().Truncate(time.Second) }
	items := func(l []Entry) []item {
		out := []item{}
		for _, e := range l {
			i := item{e.Key, e.Kind, e.Level, e.Text, at(e.Since), nil}
			if e.Over != 0 {
				t := at(e.Gone)
				i.Until = &t
			}
			out = append(out, i)
		}
		return out
	}
	b, err := json.Marshal(struct {
		Text    string    `json:"text"`
		Subject string    `json:"subject"`
		Master  string    `json:"master"`
		Time    time.Time `json:"time"`
		Test    bool      `json:"test"`
		New     []item    `json:"new"`
		Over    []item    `json:"over"`
		Still   []item    `json:"still"`
	}{m.Subject() + "\n\n" + m.Text(), m.Subject(), m.From, at(m.At), m.Test, items(m.New), items(m.Over), items(m.Still)})
	if err != nil {
		panic(err) // there is nothing in it that can't be
	}
	return b
}

// Hide takes out of an error what may be a secret: an address asked for can have
// one in it. The rest is kept short, as it can come from anywhere.
func Hide(err error, secrets ...string) error {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	s := clean(err.Error())
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "***")
		}
	}
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "..."
	}
	return errors.New(strings.TrimSuffix(s, "."))
}
