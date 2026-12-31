// Package metrics writes what is known of a process and of the cluster in the
// text format of Prometheus. The format is a few lines, so this needs no library
// for it, and a scrape makes only what it writes.
package metrics

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// ContentType is that of the text format.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Writer collects metrics. Each name is begun with Gauge, Counter or Histogram
// and has all its values after that.
type Writer struct {
	b    bytes.Buffer
	name string
}

func (w *Writer) Bytes() []byte { return w.b.Bytes() }

func (w *Writer) begin(name, kind, help string) {
	w.name = name
	fmt.Fprintf(&w.b, "# HELP %s %s\n# TYPE %s %s\n", name, strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(help), name, kind)
}

func (w *Writer) Gauge(name, help string)     { w.begin(name, "gauge", help) }
func (w *Writer) Counter(name, help string)   { w.begin(name, "counter", help) }
func (w *Writer) Histogram(name, help string) { w.begin(name, "histogram", help) }

// Add writes one value of the metric that was begun last. labels are names and
// values by turns.
func (w *Writer) Add(v float64, labels ...string) { w.add("", v, labels) }

var escape = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func (w *Writer) add(suffix string, v float64, labels []string) {
	w.b.WriteString(w.name + suffix)
	for i := 0; i+1 < len(labels); i += 2 {
		w.b.WriteByte("{,"[min(i, 1)])
		w.b.WriteString(labels[i] + `="` + escape.Replace(strings.ToValidUTF8(labels[i+1], "\ufffd")) + `"`)
	}
	if len(labels) > 1 {
		w.b.WriteByte('}')
	}
	w.b.WriteByte(' ')
	w.b.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
	w.b.WriteByte('\n')
}

// One is a gauge or counter with a single value.
func (w *Writer) One(begin func(name, help string), name, help string, v float64) {
	begin(name, help)
	w.Add(v)
}

func truth(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
