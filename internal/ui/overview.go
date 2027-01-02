package ui

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	alerts "github.com/paularlott/sennitfs/internal/alert"
	"github.com/paularlott/sennitfs/internal/meta"
)

type (
	alert struct {
		Level string `json:"level"` // "bad" or "warn"
		Text  string `json:"text"`
		// Since is when the active master found it, Unix ms, 0 if it didn't yet.
		Since int64 `json:"since"`
	}
	master struct {
		ID        string  `json:"id"`
		Addr      string  `json:"addr"`
		Storage   string  `json:"storageAddr"` // on the storage network, if it is on one
		Mode      string  `json:"mode"`
		Epoch     uint64  `json:"epoch"`
		LastIndex uint64  `json:"lastIndex"`
		Applied   uint64  `json:"applied"`
		Behind    uint64  `json:"behind"` // entries, of the furthest one
		Reachable bool    `json:"reachable"`
		SeenAgo   float64 `json:"seenAgo"` // seconds
	}
	disk struct {
		ID     string `json:"id"`
		Path   string `json:"path"`
		Error  string `json:"error"`
		Total  uint64 `json:"total"`
		Free   uint64 `json:"free"`
		Used   uint64 `json:"used"`
		Chunks uint64 `json:"chunks"`
		Up     bool   `json:"up"`
		// How often a second its files are read and written, for whatever reason.
		Reads  float64 `json:"reads"`
		Writes float64 `json:"writes"`
		// Draining: it alone is being emptied.
		Draining bool     `json:"draining"`
		Tags     []string `json:"tags"` // its own, those of the server aside
	}
	chunkServer struct {
		ID       string   `json:"id"`
		Machine  string   `json:"machine"`
		Addr     string   `json:"addr"`
		Storage  string   `json:"storageAddr"` // as for a master
		Up       bool     `json:"up"`
		DownFor  float64  `json:"downFor"`
		Draining bool     `json:"draining"`
		Disks    []disk   `json:"disks"`
		Tags     []string `json:"tags"`
		// Bytes a second, null when not known (yet).
		Read    *float64 `json:"read"`
		Written *float64 `json:"written"`
		Copied  *float64 `json:"copied"`
		// How many a second.
		Reads  *float64 `json:"reads"`
		Writes *float64 `json:"writes"`
		Copies *float64 `json:"copies"`
	}
	repair struct {
		// Checked is when the last full round over all chunks ended, Unix ms;
		// 0 when none has, and the counts may then be short.
		Checked      int64    `json:"checked"`
		Scanned      uint64   `json:"scanned"`
		Under        uint64   `json:"under"`
		Over         uint64   `json:"over"`
		Lost         uint64   `json:"lost"`
		Unused       uint64   `json:"unused"`
		UnusedNext   int64    `json:"unusedNext"` // when the first will be deleted, Unix ms, 0 for none
		Misplaced    uint64   `json:"misplaced"`  // not where they belong
		Sharing      uint64   `json:"sharing"`    // with copies on one machine
		Archived     uint64   `json:"archived"`
		Waiting      uint64   `json:"waiting"` // just written, getting their other copies
		Repairing    int      `json:"repairing"`
		CopiesMade   uint64   `json:"copiesMade"`
		CopiesCut    uint64   `json:"copiesCut"`
		LostExamples []string `json:"lostExamples"`
	}
	member struct {
		ID    string `json:"id"`
		Role  string `json:"role"`
		Addr  string `json:"addr"`
		State string `json:"state"`
	}
	drain struct {
		Server string `json:"server"`
		Disk   string `json:"disk"` // "" for the whole server
		Left   uint64 `json:"left"`
		Known  bool   `json:"known"`
		Copied bool   `json:"copied"` // elsewhere, and only to be deleted here
	}
	balance struct {
		Off   bool `json:"off"`
		Asked bool `json:"asked"`
		// Maintenance: it is stopped until somebody ends that.
		Maintenance bool   `json:"maintenance"`
		Moving      bool   `json:"moving"`
		Left        uint64 `json:"left"` // bytes, 0 while it isn't known if any chunk can move
		// The last one that was asked for ended by itself, Unix ms, having moved Ends
		// chunks. Stuck if no more could, though the disks still differ.
		Ended  int64   `json:"ended"`
		Ends   uint64  `json:"ends"`
		Stuck  bool    `json:"stuck"`
		Drains []drain `json:"drains"`
	}
	overview struct {
		Alerts  []alert       `json:"alerts"`
		Single  []string      `json:"single"` // what there is only one of: no fault, but good to know
		OneHost []string      `json:"oneHost"`
		NewKey  []string      `json:"newKey"` // what is left to do before the old cluster key can go
		Masters []master      `json:"masters"`
		Servers []chunkServer `json:"servers"`
		Repair  repair        `json:"repair"`
		Balance balance       `json:"balance"`
		Members []member      `json:"members"`
		Locked  int           `json:"locked"` // files with locks
	}
)

func (s *server) overview(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), statusWait)
	defer cancel()
	st, err := s.c.Status(ctx)
	if err != nil {
		return err
	}
	o := summarise(st)
	s.past.fill(o)
	reply(w, http.StatusOK, o)
	return nil
}

func plural(n uint64, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// seenHere are the kinds of alerts that are seen here at once, so that one that is
// gone from the status is over, although the active master looked before.
var seenHere = []string{alerts.Master, alerts.Server, alerts.Disk, alerts.Copies, alerts.Lost, alerts.Full}

// summarise makes of the status what the page shows, with what is wrong first.
func summarise(st *meta.Status) *overview {
	o := &overview{Alerts: []alert{}, Masters: []master{}, Servers: []chunkServer{}, Members: []member{}}
	o.Locked = st.Locked
	// What the active master keeps track of has a time, and may be something that
	// can't be seen here. key is what it calls that, "" for what it doesn't look at.
	var bads, warns []alert
	known := map[string]meta.Alert{}
	for _, a := range st.Alerts {
		known[a.Key] = a
	}
	say := func(l *[]alert, key, f string, a ...any) {
		level := "warn"
		if l == &bads {
			level = "bad"
		}
		*l = append(*l, alert{level, fmt.Sprintf(f, a...), known[key].Since / 1e6})
		delete(known, key)
	}

	rp := st.Repair
	o.Repair = repair{Checked: max(rp.LastRound/1e6, 0), Scanned: rp.Scanned, Under: rp.Under, Over: rp.Over, Lost: rp.Lost,
		Unused: rp.Unused, UnusedNext: rp.UnusedNext / 1e6, Misplaced: rp.Misplaced, Sharing: rp.Sharing, Archived: rp.Archived, Waiting: rp.Waiting, Repairing: rp.Repairing, CopiesMade: rp.CopiesMade, CopiesCut: rp.CopiesCut,
		LostExamples: append([]string{}, rp.LostExamples...)}
	b := st.Balance
	o.Balance = balance{Off: b.Off, Asked: b.Asked, Maintenance: st.Info.Maintenance, Moving: b.Moving, Left: b.Left, Ended: b.Ended / 1e6, Ends: b.Ends, Stuck: b.Stuck, Drains: []drain{}}
	for _, d := range b.Drains {
		o.Balance.Drains = append(o.Balance.Drains, drain{d.Server, d.Disk, d.Left, d.Known, d.Copied})
	}
	if rp.Lost > 0 {
		say(&bads, alerts.Lost+"/", "%s lost: still in use, but no copy is left.", plural(rp.Lost, "chunk is", "chunks are"))
	}
	if rp.Under > 0 {
		say(&bads, alerts.Copies+"/", "%s too few copies.", plural(rp.Under, "chunk has", "chunks have"))
	}

	var furthest uint64
	for _, m := range st.Masters {
		furthest = max(furthest, m.LastIndex)
	}
	active := 0
	for _, m := range st.Masters {
		o.Masters = append(o.Masters, master{ID: m.ID, Addr: m.Addr, Storage: m.Second, Mode: m.Mode, Epoch: m.Epoch, LastIndex: m.LastIndex,
			Applied: m.Applied, Behind: furthest - m.LastIndex, Reachable: m.Reachable, SeenAgo: m.SecondsSinceSeen})
		switch {
		case !m.Reachable:
			say(&bads, meta.Named(alerts.Master, m.ID), "Master %s can't be reached.", m.ID)
		case m.Mode == "active":
			active++
		case strings.HasPrefix(m.Mode, "stopped"):
			say(&bads, meta.Named(alerts.Master, m.ID), "Master %s has stopped taking part. See its log for the reason.", m.ID)
		case m.Mode == "recovering":
			say(&warns, "", "Master %s is recovering and doesn't count towards a majority.", m.ID)
		}
	}
	if active == 0 {
		say(&bads, "", "No master is active.")
	}

	if st.Space.Full != "" {
		say(&bads, alerts.Full+"/", "Nothing more can be written: %s.", st.Space.Full)
	}
	if st.Space.Waits != "" {
		say(&bads, "", "Copies can't be created or moved: %s.", st.Space.Waits)
	}
	for _, x := range st.Space.Filling {
		say(&warns, "", "Nearly full: %s.", x)
	}

	for _, v := range st.Servers {
		c := chunkServer{ID: v.ID, Machine: v.Machine, Addr: v.Addr, Storage: v.Second, Up: v.Up, DownFor: v.DownFor, Draining: v.Draining, Disks: []disk{}, Tags: append([]string{}, v.Tags...)}
		if !v.Up {
			say(&bads, meta.Named(alerts.Server, v.ID), "Chunk server %s is down.", v.ID)
		}
		if v.Draining {
			say(&warns, "", "Chunk server %s is draining.", v.ID)
		}
		for _, d := range v.DiskStats {
			c.Disks = append(c.Disks, disk{ID: d.ID, Path: d.Path, Error: d.Error, Total: d.Total, Free: d.Free,
				Used: d.Used, Chunks: d.Chunks, Reads: d.Reads, Writes: d.Writes, Up: d.Up && v.Up, Draining: slices.Contains(v.DrainDisks, d.ID), Tags: append([]string{}, v.DiskTags[d.ID]...)})
			if slices.Contains(v.DrainDisks, d.ID) {
				say(&warns, "", "Disk %s on %s is draining.", d.Path, v.ID)
			}
			name := alerts.DiskName(v.ID, d.Path)
			switch {
			case d.Error != "":
				say(&bads, meta.Named(alerts.Disk, name), "Disk %s on %s: %s", d.Path, v.ID, d.Error)
			case v.Up && !d.Up:
				say(&bads, meta.Named(alerts.Disk, name), "Disk %s on %s is down.", d.Path, v.ID)
			case v.Up && d.Total > 0 && d.Free < d.Total/10:
				l, key := &warns, meta.Named(alerts.DiskFull, name)
				if known[key].Level == meta.AlertBad { // nearly all of it
					l = &bads
				}
				say(l, key, "Disk %s on %s is over 90%% full.", d.Path, v.ID)
			}
		}
		o.Servers = append(o.Servers, c)
	}
	if len(st.Servers) == 0 {
		say(&warns, "", "There are no chunk servers yet, so no files can be stored.")
	}
	o.Single, o.OneHost = append([]string{}, st.Single()...), append([]string{}, st.OneHost()...)
	if o.NewKey = []string{}; st.KeyChange != nil {
		if o.NewKey = append(o.NewKey, st.KeyChange.Left()...); st.KeyChange.Done() {
			o.NewKey = append(o.NewKey, "everything has it, so you can remove the old key: sennit key rotate --finish")
		}
	}
	if st.Info.Maintenance {
		say(&warns, "", "Maintenance: Until you end it, the cluster will not rebalance storage or repair under-replicated chunks.")
	}
	for _, m := range st.Members {
		// Masters and chunk servers have lists of their own.
		if !slices.ContainsFunc(strings.Split(m.Role, ","), func(r string) bool { return r != "master" && r != "chunks" }) {
			continue
		}
		o.Members = append(o.Members, member{m.ID, m.Role, m.Addr, m.State})
	}
	for _, a := range st.Alerts { // in their order
		if _, left := known[a.Key]; !left || a.Raised == 0 || a.Ending || slices.Contains(seenHere, a.Kind) {
			continue
		}
		x := alert{a.Level, a.Text, a.Since / 1e6}
		if a.Level == meta.AlertBad {
			bads = append(bads, x)
		} else {
			warns = append(warns, x)
		}
	}
	o.Alerts = append(append(o.Alerts, bads...), warns...)
	return o
}

func (s *server) balance(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		On *bool `json:"on"`
	}
	if err := input(r, &in); err != nil {
		return err
	}
	if in.On == nil {
		return bad("on is missing.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	if err := s.c.Balance(ctx, *in.On); err != nil {
		return err
	}
	s.log.Info("ui: evening out disks", "on", *in.On)
	reply(w, http.StatusOK, struct{}{})
	return nil
}

// maintenance stops evening out, or lets it go on.
func (s *server) maintenance(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		On *bool `json:"on"`
	}
	if err := input(r, &in); err != nil {
		return err
	}
	if in.On == nil {
		return bad("on is missing.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	if err := s.c.Maintenance(ctx, *in.On); err != nil {
		return err
	}
	s.log.Info("ui: maintenance", "on", *in.On)
	reply(w, http.StatusOK, struct{}{})
	return nil
}

// tag sets the tags of a chunk server, or of one of its disks.
func (s *server) tag(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Disk string    `json:"disk"` // its id, "" for the whole server
		Tags *[]string `json:"tags"`
	}
	if err := input(r, &in); err != nil {
		return err
	}
	if in.Tags == nil {
		return bad("tags is missing.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	st, err := s.c.Status(ctx)
	if err != nil {
		return err
	}
	q := &meta.TagServer{ID: r.PathValue("id"), Disk: in.Disk, Add: *in.Tags}
	for _, v := range st.Servers {
		if v.ID == q.ID {
			q.Remove = v.Tags
			if in.Disk != "" {
				q.Remove = v.DiskTags[in.Disk]
			}
		}
	}
	if err := s.c.TagServer(ctx, q); err != nil {
		return err
	}
	s.log.Info("ui: tags set", "server", q.ID, "disk", in.Disk, "tags", *in.Tags)
	reply(w, http.StatusOK, struct{}{})
	return nil
}

func (s *server) drain(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Drain *bool  `json:"drain"`
		Disk  string `json:"disk"` // its id, "" for the whole server
	}
	if err := input(r, &in); err != nil {
		return err
	}
	if in.Drain == nil {
		return bad("drain is missing.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	id := r.PathValue("id")
	if err := s.c.DrainDisk(ctx, id, in.Disk, *in.Drain); err != nil {
		return err
	}
	s.log.Info("ui: chunk server drain", "server", id, "disk", in.Disk, "drain", *in.Drain)
	reply(w, http.StatusOK, struct{}{})
	return nil
}
