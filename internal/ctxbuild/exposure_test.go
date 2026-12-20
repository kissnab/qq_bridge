package ctxbuild

import (
	"testing"

	"github.com/kissnab/claude_bridge/internal/store"
)

func TestSubmittedDigestExposure(t *testing.T) {
	f := setup(t)
	f.withDigest(sample)
	_, last := f.backlog(200)
	_, pl, built := f.full(BuildSpec{Att: "a", Ses: "s", NewSession: true, ToSeq: last, Triggers: []int64{last}})
	if pl.DigestRow() == nil {
		t.Fatal("missing digest")
	}
	err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := store.Insert(f.ctx, tx, &store.Session{ID: "s", Chat: f.g, State: "active", SystemParts: []byte("{}"), ModelUsage: []byte("{}"), OpenedAt: f.now}); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.Attempt{ID: "a", SesID: "s", SessionDecision: "new:none", StartedAt: f.now}); err != nil {
			return err
		}
		return f.b.MarkSubmitted(f.ctx, tx, built.ManifestID, f.now)
	})
	if err != nil {
		t.Fatal(err)
	}
	s, ok, err := store.Get[store.Session](f.ctx, f.db, "ses_id='s'")
	if err != nil || !ok || !s.ExposureComplete {
		t.Fatal(s, err)
	}
	for _, src := range pl.dg.sources {
		n, err := store.Count[store.SessionExposure](f.ctx, f.db, "ses_id='s' AND att_id='a' AND source_type='message' AND source_ref=? AND source_ver=?", itoa(src[0]), itoa(src[1]))
		if err != nil || n != 1 {
			t.Fatal(src, n, err)
		}
	}
}
