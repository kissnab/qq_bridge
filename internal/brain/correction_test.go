package brain

import (
	"context"
	"errors"
	"testing"
)

type refusingCorrection struct {
	*recUsage
	corrections int
}

func (u *refusingCorrection) Correction(context.Context, int64) error {
	u.corrections++
	return errors.New("校正额度不足")
}

func TestFormatFixNeedsReservation(t *testing.T) {
	e := newEnv(t, ok("[沉默]\n其实想说"), ok("好"))
	u := &refusingCorrection{recUsage: e.usage}
	spec := e.spec()
	spec.Usage = u
	res := e.r.Run(context.Background(), spec)
	if u.corrections != 1 || len(res.Runs) != 1 || res.OK {
		t.Fatalf("correction预留次数=%d，运行段=%d，成功=%v；额度拒绝后应不启动 r1", u.corrections, len(res.Runs), res.OK)
	}
}
