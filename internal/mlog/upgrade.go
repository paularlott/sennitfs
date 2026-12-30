package mlog

import "fmt"

// upgrade takes over the data of 0.1.0, whose masters were a fixed list and had
// their places in it as numbers. They keep those. It can go once no such data
// is left.
func (n *Node) upgrade(hs HardState) (HardState, error) {
	hs.Disk = newDisk()
	if hs.Recovering && !hs.Tail {
		// It may as well be a log of today of which nothing is left. The others
		// know its number.
		return hs, n.cfg.Storage.SaveHard(hs)
	}
	me, ok := n.founding.named(n.cfg.ID)
	if !ok {
		return hs, fmt.Errorf("the data is of a master of 0.1.0, but %q isn't in the list of masters", n.cfg.ID)
	}
	for _, m := range n.founding.Members {
		if w, ok := n.cfg.Storage.Witness(m.ID); ok {
			if err := n.cfg.Storage.SaveWitness(witnessOf(m.Number), w); err != nil {
				return hs, err
			}
		}
	}
	hs.Number, hs.Numbered, hs.Founding = me.Number, true, string(n.founding.encode())
	return hs, n.cfg.Storage.SaveHard(hs)
}
