package metrics

import (
	"cmp"
	"maps"
	"runtime"
	rt "runtime/metrics"
	"slices"
	"syscall"
	"time"

	"github.com/paularlott/sennitfs/internal/timing"
	"github.com/paularlott/sennitfs/internal/version"
)

var started = time.Now()

// Process writes what any process has. roles are those it runs.
func Process(w *Writer, roles []string) {
	w.Gauge("sennit_build_info", "Always 1, with the version of SennitFS and of Go.")
	w.Add(1, "version", version.Version, "goversion", runtime.Version())
	w.Gauge("sennit_role", "Always 1, for each role that this process runs.")
	for _, r := range roles {
		w.Add(1, "role", r)
	}

	type op struct {
		name string
		n    int64
		took time.Duration
	}
	var ops []op
	timing.Each(func(name string, n int64, took time.Duration) { ops = append(ops, op{name, n, took}) })
	slices.SortFunc(ops, func(a, b op) int { return cmp.Compare(a.name, b.name) })
	if len(ops) > 0 {
		w.Counter("sennit_operations_total", "What this process asked of masters and chunk servers, by kind.")
		for _, o := range ops {
			w.Add(float64(o.n), "op", o.name)
		}
		w.Counter("sennit_operation_seconds_total", "How long that took in all.")
		for _, o := range ops {
			w.Add(o.took.Seconds(), "op", o.name)
		}
	}

	s := []rt.Sample{{Name: "/sched/goroutines:goroutines"}, {Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"}, {Name: "/gc/cycles/total:gc-cycles"}}
	rt.Read(s) // which stops nothing, unlike runtime.ReadMemStats
	v := func(i int) float64 {
		if s[i].Value.Kind() != rt.KindUint64 {
			return 0
		}
		return float64(s[i].Value.Uint64())
	}
	w.One(w.Gauge, "go_goroutines", "Goroutines there are.", v(0))
	w.One(w.Gauge, "go_memstats_heap_alloc_bytes", "Memory in use by objects.", v(1))
	w.One(w.Gauge, "go_memstats_sys_bytes", "Memory taken from the system.", v(2))
	w.One(w.Gauge, "go_memstats_heap_released_bytes", "Memory of that which was given back.", v(3))
	w.One(w.Counter, "go_gc_cycles_total", "Garbage collections.", v(4))
	w.One(w.Gauge, "process_start_time_seconds", "When this process started, in Unix time.", float64(started.UnixMilli())/1e3)
	var u syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &u) == nil {
		w.One(w.Counter, "process_cpu_seconds_total", "Time of processors used.", float64(u.Utime.Nano()+u.Stime.Nano())/1e9)
	}
}

// Uploads writes how much memory uploads hold that they share, by role.
func Uploads(w *Writer, held map[string]int64) {
	if len(held) == 0 {
		return
	}
	w.Gauge("sennit_upload_memory_bytes", "Memory that uploads hold of the 128 MiB they share. When all is in use they go on in smaller steps.")
	for _, kind := range slices.Sorted(maps.Keys(held)) {
		w.Add(float64(held[kind]), "role", kind)
	}
}
