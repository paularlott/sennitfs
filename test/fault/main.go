//go:build linux

// Command fault runs a cluster of real processes, each in a network namespace
// of its own, breaks parts of it while clients write, and checks every write
// that was acknowledged. It needs root and is meant for a container: see run.sh.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/paularlott/sennitfs/internal/app"
	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/mlog"
	"github.com/paularlott/sennitfs/internal/wire"
)

var (
	masters  = flag.Int("masters", 3, "")
	chunks   = flag.Int("chunks", 0, "chunk servers; 0 tests metadata alone")
	copies   = flag.Int("copies", 2, "of each chunk")
	writes   = flag.Int("write-copies", 2, "how many a write waits for")
	chunk    = flag.Int("bucket-chunk", 128<<10, "what the files are cut in")
	duration = flag.Duration("for", 60*time.Second, "how long to break things")
	workers  = flag.Int("workers", 12, "clients writing")
	seed     = flag.Uint64("seed", 1, "")
	only     = flag.String("only", "", "only faults whose name has this in it")
	keys     = flag.Bool("keys", true, "chunk servers have keys of their own, and clients one for the bucket alone")
	bin      = flag.String("bin", "/sennit", "")
)

const (
	driver = "10.77.0.1"
	// dir is made by this program and has to be missing when it starts, so what
	// it deletes below it is its own.
	dir = "/sennit-fault-work"
)

type node struct {
	name, ip string
	master   bool
	cmd      *exec.Cmd
	exited   chan struct{}
	log      *os.File
}

type cluster struct {
	key     wire.ClusterKey
	peers   []wire.Peer
	nodes   []*node
	caller  *wire.Caller // with the cluster key
	limited *wire.Caller // what the clients have
	r       *rand.Rand
	begun   time.Time
}

// remote is a new connection to the masters, by the list everybody has.
func (c *cluster) remote(by *wire.Caller) *wire.Remote {
	d, _ := wire.NewDirectory(by, c.peers, "", quiet)
	return wire.NewRemote(by, d)
}

// makeKeys has the masters make the keys of the others.
func (c *cluster) makeKeys() {
	c.limited = c.caller
	if !*keys {
		return
	}
	cl := client.New(client.Config{Cluster: c.remote(c.caller), Gateway: "keys", Kind: "test", Patience: 30 * time.Second})
	defer cl.Close()
	for _, n := range c.of(false) {
		p, err := wire.NewKey(context.Background(), &meta.NewKey{Name: n.name, Roles: []string{string(wire.RoleChunks)}}, cl.Do)
		must(err)
		b, err := p.File()
		must(err)
		must(os.WriteFile(filepath.Join(dir, n.name+".key"), b, 0600))
	}
	p, err := wire.NewKey(context.Background(), &meta.NewKey{Name: "clients", Roles: []string{string(wire.RoleMount)}, Limited: true, Grants: []meta.Grant{{Bucket: "test", Write: true}}}, cl.Do)
	must(err)
	_, conf, err := p.TLS()
	must(err)
	c.limited = wire.NewCaller(conf)
}

func sh(format string, a ...any) {
	c := fmt.Sprintf(format, a...)
	if out, err := exec.Command("sh", "-c", c).CombinedOutput(); err != nil {
		fatal("%s: %v: %s", c, err, out)
	}
}

func must(err error) {
	if err != nil {
		fatal("%v", err)
	}
}

func fatal(format string, a ...any) {
	fmt.Printf("HARNESS ERROR: "+format+"\n", a...)
	os.Exit(3)
}

func (c *cluster) say(format string, a ...any) {
	fmt.Printf("%6.1fs %s\n", time.Since(c.begun).Seconds(), fmt.Sprintf(format, a...))
}

func (n *node) addr() string { return n.ip + ":7700" }
func (n *node) data() string { return filepath.Join(dir, n.name) }

func (c *cluster) setup() {
	must(os.Mkdir(dir, 0700))
	sh("ip link add br0 type bridge && ip addr add %s/24 dev br0 && ip link set br0 up", driver)
	add := func(name string, i int, master bool) {
		n := &node{name: name, ip: fmt.Sprintf("10.77.0.%d", i), master: master}
		sh("ip netns add %[1]s && ip link add v%[1]s type veth peer name eth0 netns %[1]s && ip link set v%[1]s master br0 up && "+
			"ip netns exec %[1]s ip addr add %[2]s/24 dev eth0 && ip netns exec %[1]s ip link set eth0 up && ip netns exec %[1]s ip link set lo up", name, n.ip)
		c.nodes = append(c.nodes, n)
	}
	for i := range *masters {
		add(fmt.Sprintf("m%d", i+1), 11+i, true)
	}
	for i := range *chunks {
		add(fmt.Sprintf("c%d", i+1), 21+i, false)
	}
	var list []string
	for _, n := range c.nodes {
		if n.master {
			list = append(list, n.name+"="+n.addr())
			c.peers = append(c.peers, wire.Peer{ID: n.name, Addr: n.addr()})
		}
	}
	d := func(s int) app.Duration { return app.Duration(time.Duration(s) * time.Second) }
	for _, n := range c.nodes {
		conf := &app.Config{Name: n.name, ClusterKey: c.key.String(), Masters: list, Data: n.data(), Listen: n.addr()}
		if n.master {
			// Everything is deleted as early as can be, so that deleting what
			// is wanted shows.
			conf.Master = &app.MasterConfig{ChunkSize: 64 << 10, TicketTime: d(20), UnusedTime: d(6), RemovedTime: d(4), UnfinishedTime: d(60),
				DownWait: d(5), DeleteWait: d(2), LeftoverWait: d(30), ScanEvery: d(3), Repairs: 16}
		} else {
			if *keys {
				conf.ClusterKey, conf.KeyFile = "", n.name+".key"
			}
			conf.Chunks = &app.ChunksConfig{Disks: []string{n.data() + "/disk1", n.data() + "/disk2"}, MinFreeMB: 200, ScrubMBps: 200, ScrubEvery: d(5)}
		}
		f, err := os.Create(filepath.Join(dir, n.name+".toml"))
		must(err)
		must(toml.NewEncoder(f).Encode(conf))
		f.Close()
		n.log, err = os.Create(filepath.Join(dir, n.name+".log"))
		must(err)
	}
}

func (n *node) start(flags ...string) {
	args := append([]string{"netns", "exec", n.name, *bin, "run", "--config", filepath.Join(dir, n.name+".toml")}, flags...)
	n.cmd = exec.Command("ip", args...)
	n.cmd.Stdout, n.cmd.Stderr = n.log, n.log
	must(n.cmd.Start())
	ch, cmd := make(chan struct{}), n.cmd
	n.exited = ch
	go func() { cmd.Wait(); close(ch) }()
}

// crashed says whether a process that should run has ended.
func (n *node) crashed() bool {
	select {
	case <-n.exited:
		return true
	default:
		return false
	}
}

func (n *node) kill() {
	n.cmd.Process.Kill()
	<-n.exited
}

func (n *node) pause(on bool) {
	s := syscall.SIGCONT
	if on {
		s = syscall.SIGSTOP
	}
	n.cmd.Process.Signal(s)
}

// cut drops packets: what n sends to ip (out), and what it gets from it (in).
func (n *node) cut(ip string, in, out bool) {
	if in {
		sh("ip netns exec %s iptables -A INPUT -s %s -j DROP", n.name, ip)
	}
	if out {
		sh("ip netns exec %s iptables -A OUTPUT -d %s -j DROP", n.name, ip)
	}
}

func (n *node) heal() { sh("ip netns exec %s iptables -F", n.name) }

func (c *cluster) ping(n *node) (s mlog.Status, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := c.caller.Call(ctx, n.addr(), "/master/ping", struct{}{}, &s)
	return s, err == nil
}

func (c *cluster) of(master bool) (l []*node) {
	for _, n := range c.nodes {
		if n.master == master {
			l = append(l, n)
		}
	}
	return l
}

// active finds the active master: of those that think so, the one with the
// highest epoch.
func (c *cluster) active() *node {
	var best *node
	var epoch uint64
	for _, n := range c.of(true) {
		if s, ok := c.ping(n); ok && s.Mode == "active" && s.Promised > epoch {
			best, epoch = n, s.Promised
		}
	}
	return best
}

// settled waits until every master takes part and one is active.
func (c *cluster) settled(limit time.Duration) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		active, following := 0, 0
		for _, n := range c.of(true) {
			if s, ok := c.ping(n); ok {
				switch s.Mode {
				case "active":
					active++
				case "following":
					following++
				}
			}
		}
		if active == 1 && active+following == *masters {
			return true
		}
	}
	return false
}

func (c *cluster) status() *meta.Status {
	cl := client.New(client.Config{Cluster: c.remote(c.caller), Gateway: "status", Kind: "test", Patience: 3 * time.Second})
	s, err := cl.Status(context.Background())
	if err != nil {
		return nil
	}
	return s
}

// repaired waits until the active master has looked through everything twice
// from now on and found nothing missing.
func (c *cluster) repaired(limit time.Duration) (bool, *meta.Status) {
	from := time.Now().UnixNano()
	rounds, last := 0, int64(0)
	var s *meta.Status
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		x := c.status()
		if x == nil {
			continue
		}
		s = x
		up := 0
		for _, v := range s.Servers {
			if v.Up {
				up++
			}
		}
		if s.Repair.LastRound > from && s.Repair.LastRound != last {
			last = s.Repair.LastRound
			if s.Repair.Under == 0 && s.Repair.Lost == 0 && up == *chunks {
				rounds++
			} else {
				rounds = 0
				c.say("not yet: %d too few, %d lost, %d servers up", s.Repair.Under, s.Repair.Lost, up)
			}
		}
		if rounds >= 2 {
			return true, s
		}
	}
	return false, s
}

type fault struct {
	name   string
	weight int
	run    func(c *cluster)
}

func (c *cluster) hold(min, max float64) {
	time.Sleep(time.Duration((min + c.r.Float64()*(max-min)) * 1e9))
}

func (c *cluster) pickMaster(active bool) *node {
	a := c.active()
	if active && a != nil {
		return a
	}
	l := slices.DeleteFunc(c.of(true), func(n *node) bool { return n == a })
	return l[c.r.IntN(len(l))]
}

func (c *cluster) pickChunks() *node { l := c.of(false); return l[c.r.IntN(len(l))] }

// isolate cuts a node off in one of several ways.
func (c *cluster) isolate(n *node) {
	in, out := true, true
	how := "both ways"
	switch c.r.IntN(4) {
	case 0:
		out, how = false, "it hears nothing"
	case 1:
		in, how = false, "nobody hears it"
	}
	clients := c.r.IntN(2) == 0
	if clients {
		how += ", clients still reach it"
	}
	c.say("cutting off %s: %s", n.name, how)
	stats["cut "+strings.TrimSuffix(how, ", clients still reach it")]++
	for _, o := range c.nodes {
		if o != n {
			n.cut(o.ip, in, out)
		}
	}
	if !clients {
		n.cut(driver, in, out)
	}
}

var stats = map[string]int{}

func faults() []fault {
	both := func(name string, weight int, pick func(*cluster) *node, do func(*cluster, *node)) fault {
		return fault{name, weight, func(c *cluster) { do(c, pick(c)) }}
	}
	activeM := func(c *cluster) *node { return c.pickMaster(true) }
	otherM := func(c *cluster) *node { return c.pickMaster(false) }
	chunk := func(c *cluster) *node { return c.pickChunks() }
	cut := func(c *cluster, n *node) { c.isolate(n); c.hold(4, 12); n.heal() }
	kill := func(c *cluster, n *node) {
		c.say("killing %s", n.name)
		n.kill()
		c.hold(0, 8)
		n.start()
	}
	pause := func(c *cluster, n *node) {
		c.say("pausing %s", n.name)
		n.pause(true)
		c.hold(2, 12)
		n.pause(false)
	}
	old := func(c *cluster, n *node) {
		c.say("%s comes back with old data", n.name)
		n.kill()
		copied := n.data() + ".old"
		must(os.RemoveAll(copied))
		sh("cp -a %s %s", n.data(), copied)
		n.start()
		c.settled(30 * time.Second)
		c.hold(3, 8)
		n.kill()
		must(os.RemoveAll(n.data()))
		must(os.Rename(copied, n.data()))
		var flags []string
		if n.master && c.r.IntN(2) == 0 {
			flags = append(flags, "--recover-master")
		}
		n.start(flags...)
	}
	wipe := func(c *cluster, n *node) {
		c.say("%s comes back with an empty disk", n.name)
		n.kill()
		c.hold(0, 4)
		must(os.RemoveAll(n.data()))
		n.start()
	}
	l := []fault{
		both("cut active master", 6, activeM, cut),
		both("cut other master", 2, otherM, cut),
		both("kill active master", 2, activeM, kill),
		both("kill other master", 1, otherM, kill),
		both("pause active master", 2, activeM, pause),
		both("pause other master", 1, otherM, pause),
		both("active master with old data", 1, activeM, old),
		both("other master with old data", 1, otherM, old),
		both("active master wiped", 1, activeM, wipe),
		both("other master wiped", 1, otherM, wipe),
		{"one link between masters cut", 2, func(c *cluster) {
			a, b := activeM(c), otherM(c)
			in, out := true, true
			if k := c.r.IntN(3); k == 0 {
				in = false
			} else if k == 1 {
				out = false
			}
			c.say("cutting %s from %s: in %v, out %v", a.name, b.name, in, out)
			a.cut(b.ip, in, out)
			c.hold(4, 12)
			a.heal()
		}},
		{"all masters killed", 1, func(c *cluster) {
			c.say("killing all masters")
			for _, n := range c.of(true) {
				n.kill()
			}
			for _, n := range c.of(true) {
				c.hold(0, 1)
				n.start()
			}
		}},
		{"cut active while another is paused", 1, func(c *cluster) {
			a := activeM(c)
			b := otherM(c)
			b.pause(true)
			c.isolate(a)
			c.hold(3, 6)
			b.pause(false)
			c.hold(3, 8)
			a.heal()
		}},
	}
	if *chunks > 0 {
		l = append(l,
			both("cut chunk server", 3, chunk, cut),
			both("kill chunk server", 3, chunk, kill),
			both("pause chunk server", 3, chunk, pause),
			both("chunk server with old data", 2, chunk, old),
			both("chunk server wiped", 2, chunk, wipe),
			both("disk wiped", 2, chunk, func(c *cluster, n *node) {
				c.say("%s loses a disk", n.name)
				n.kill()
				must(os.RemoveAll(n.data() + "/disk1"))
				n.start() // as if it weren't mounted
				c.hold(0, 10)
				n.kill()
				n.start("--accept-new-disks")
			}),
			both("chunk server and active master cut", 2, chunk, func(c *cluster, n *node) {
				a := activeM(c)
				c.isolate(n)
				c.isolate(a)
				c.hold(4, 12)
				n.heal()
				a.heal()
			}),
			both("chunks damaged on disk", 1, chunk, func(c *cluster, n *node) {
				n.kill()
				c.say("damaged %d places on %s", damage(n, c.r), n.name)
				n.start()
			}),
			fault{"all chunk servers killed", 1, func(c *cluster) {
				c.say("killing all chunk servers")
				for _, n := range c.of(false) {
					n.kill()
				}
				for _, n := range c.of(false) {
					n.start()
				}
			}},
		)
	}
	return l
}

// damage overwrites some bytes in the packs of one disk, at 1 to 20 places in
// each.
func damage(n *node, r *rand.Rand) (hit int) {
	l, _ := filepath.Glob(n.data() + "/disk2/packs/*.pack")
	for _, p := range l {
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		if fi, err := f.Stat(); err == nil && fi.Size() > 10_000 {
			for range 1 + r.IntN(20) {
				f.WriteAt([]byte("damage!"), r.Int64N(fi.Size()-7))
				hit++
			}
		}
		f.Close()
	}
	return hit
}

func main() {
	flag.Parse()
	c := &cluster{key: wire.NewClusterKey(), r: rand.New(rand.NewPCG(*seed, 77)), begun: time.Now()}
	_, tlsc, err := c.key.TLS()
	must(err)
	c.caller = wire.NewCaller(tlsc)
	c.setup()
	for _, n := range c.of(true) {
		n.start()
	}
	if !c.settled(40 * time.Second) {
		c.logs()
		fatal("the cluster didn't start")
	}
	c.makeKeys()
	for _, n := range c.of(false) {
		n.start()
	}
	w := newWork(c)
	w.start()
	time.Sleep(2 * time.Second)

	var deck []fault
	for _, f := range faults() {
		if !strings.Contains(f.name, *only) {
			continue
		}
		for range f.weight {
			deck = append(deck, f)
		}
	}
	failed := 0
	fail := func(f string, a ...any) { failed++; c.say("FAILURE: "+f, a...) }
	var gaps []time.Duration
	for end := time.Now().Add(*duration); time.Now().Before(end) && failed == 0 && w.failures() == 0; {
		f := deck[c.r.IntN(len(deck))]
		stats[f.name]++
		at := time.Now()
		f.run(c)
		c.say("over: %s", f.name)
		// Two masters may not lose their memory at once, nor two chunk servers,
		// so each fault is got over before the next.
		if !c.settled(60 * time.Second) {
			fail("the masters didn't recover from: %s", f.name)
		}
		if *chunks > 0 {
			if ok, s := c.repaired(90 * time.Second); !ok {
				b, _ := json.Marshal(s)
				fail("the chunks weren't repaired after: %s: %s", f.name, b)
			}
		}
		if g := w.longestGap(at); strings.HasPrefix(f.name, "cut active") {
			gaps = append(gaps, g)
		}
		for _, n := range c.nodes {
			if n.crashed() {
				fail("%s ended by itself", n.name)
			}
		}
		time.Sleep(time.Duration(c.r.IntN(1500)) * time.Millisecond)
	}
	w.stop()
	if !c.settled(60 * time.Second) {
		fail("the masters aren't all there at the end")
	}
	w.verify()
	c.same(fail)
	if *chunks > 0 {
		c.deleted(w, fail)
	}

	slices.Sort(gaps)
	res := map[string]any{"seed": *seed, "faults": stats, "work": w.count(), "failures": failed + w.failures()}
	if len(gaps) > 0 {
		res["stop_after_cut_active_s"] = map[string]float64{"middle": gaps[len(gaps)/2].Seconds(), "longest": gaps[len(gaps)-1].Seconds()}
	}
	b, _ := json.Marshal(res)
	fmt.Printf("RESULT %s\n", b)
	if failed+w.failures() > 0 {
		c.logs()
		fmt.Println("FAILED")
		os.Exit(1)
	}
	fmt.Println("PASSED")
}

// same checks that all masters have the same state and that it makes sense.
func (c *cluster) same(fail func(string, ...any)) {
	for try := 0; ; try++ {
		sums := map[string]bool{}
		var all []wire.Checked
		for _, n := range c.of(true) {
			var x wire.Checked
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			err := c.caller.Call(ctx, n.addr(), "/master/check", struct{}{}, &x)
			cancel()
			if err != nil {
				fail("checking %s: %v", n.name, err)
				return
			}
			for _, p := range x.Problems {
				fail("%s: %s", n.name, p)
			}
			sums[fmt.Sprint(x.Index, x.Sum)] = true
			all = append(all, x)
		}
		if len(sums) == 1 {
			c.say("all masters have the same state at entry %d", all[0].Index)
			return
		}
		if try == 40 {
			fail("the masters' states differ: %+v", all)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (c *cluster) logs() {
	for _, n := range c.nodes {
		b, _ := os.ReadFile(filepath.Join(dir, n.name+".log"))
		lines := strings.Split(string(b), "\n")
		fmt.Printf("---- %s\n%s\n", n.name, strings.Join(lines[max(0, len(lines)-80):], "\n"))
	}
}

var quiet = slog.New(slog.DiscardHandler)
