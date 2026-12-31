package nfs

import (
	"errors"

	gonfs "github.com/willscott/go-nfs"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

func fail(s gonfs.NFSStatus, err error) error {
	return &gonfs.NFSStatusError{NFSStatus: s, WrappedErr: err}
}

func codeOf(err error) gonfs.NFSStatus {
	var e *gonfs.NFSStatusError
	if errors.As(err, &e) {
		return e.NFSStatus
	}
	return gonfs.NFSStatusIO
}

// status turns the cluster's error into NFS's. A cluster that can't answer is
// JUKEBOX (DELAY in v4), on which clients ask again. again says whether that
// is right as well when the change may have been made: it isn't where a second
// try would find the first one's work and fail on it.
func status(err error, again bool) error {
	if err == nil {
		return nil
	}
	var n *gonfs.NFSStatusError
	if errors.As(err, &n) {
		return err
	}
	var u *client.Unknown
	if errors.As(err, &u) {
		if again {
			return fail(gonfs.NFSStatusJukebox, err)
		}
		return fail(gonfs.NFSStatusIO, err)
	}
	var e *meta.Error
	if !errors.As(err, &e) {
		return fail(gonfs.NFSStatusJukebox, err) // the network, or this server closing
	}
	s := gonfs.NFSStatusIO // for meta.Lost, too
	switch e.Code {
	case meta.NoEntry, meta.NoBucket:
		s = gonfs.NFSStatusNoEnt
	case meta.Exists:
		s = gonfs.NFSStatusExist
	case meta.NotDir:
		s = gonfs.NFSStatusNotDir
	case meta.IsDir:
		s = gonfs.NFSStatusIsDir
	case meta.NotEmpty:
		s = gonfs.NFSStatusNotEmpty
	case meta.Invalid:
		s = gonfs.NFSStatusInval
	case meta.CrossBucket:
		s = gonfs.NFSStatusXDev
	case meta.Stale:
		s = gonfs.NFSStatusStale
	case meta.Denied:
		s = gonfs.NFSStatusAccess
	case meta.Retained:
		s = gonfs.NFSStatusPerm // as for a file that was made immutable
	case meta.ReadOnly:
		s = gonfs.NFSStatusROFS
	case meta.TooMany:
		s = gonfs.NFSStatusMlink
	case meta.Quota:
		s = gonfs.NFSStatusDQuot
	case meta.Full:
		s = gonfs.NFSStatusNoSPC
	case meta.TooBig:
		s = gonfs.NFSStatusFBig
	case meta.Changed, meta.NeedChunks, meta.NoSession, meta.Locked, meta.NotActive, meta.Unavailable:
		s = gonfs.NFSStatusJukebox // refused, so not done
	}
	return fail(s, err)
}
