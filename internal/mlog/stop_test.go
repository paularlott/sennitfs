package mlog

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// yes is a network where the others agree to everything.
type yes struct{}

func (yes) Prepare(_ context.Context, _ Member, q *PrepareReq) (*PrepareResp, error) {
	return &PrepareResp{OK: true, Promised: q.Epoch}, nil
}
func (yes) Append(_ context.Context, _ Member, q *AppendReq) (*AppendResp, error) {
	return &AppendResp{OK: true, Votes: true, Promised: q.Epoch, Match: q.Prev.Index + uint64(len(q.Entries))}, nil
}
func (yes) Fetch(context.Context, Member, *FetchReq) (*FetchResp, error) {
	return nil, errors.New("no")
}
func (yes) Confirm(_ context.Context, _ Member, q *ConfirmReq) (*ConfirmResp, error) {
	return &ConfirmResp{OK: true, Promised: q.Epoch}, nil
}
func (yes) Ask(context.Context, Member, *AskReq) (*AskResp, error) {
	return &AskResp{Ready: true}, nil
}
func (yes) Snapshot(context.Context, Member) (io.ReadCloser, error) { return nil, errors.New("no") }

// Stop has to wait for everything the node began, also what a request begins
// just then: the storage is closed after it.
func TestStopDuringRequests(t *testing.T) {
	for i := range 300 {
		n, err := New(Config{ID: "a", Founders: masters("a", "b", "c"), WitnessEvery: 20 * time.Microsecond, Storage: newMemStorage(), TrustData: true, Transport: yes{},
			State: &memState{ids: map[string]bool{}, orac: &oracle{entries: map[uint64]Entry{}}}})
		if err != nil {
			t.Fatal(err)
		}
		n.Start()
		for !n.Ready() {
			time.Sleep(10 * time.Microsecond)
		}
		if i%2 == 0 {
			if err := n.Activate(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		if i%2 == 1 {
			wg.Go(func() { n.Activate(context.Background()) })
		}
		for range 4 {
			wg.Go(func() {
				for range 20 {
					n.ReadBarrier(context.Background())
				}
			})
		}
		time.Sleep(time.Duration(i%10) * 10 * time.Microsecond)
		n.Stop()
		wg.Wait()
	}
}
