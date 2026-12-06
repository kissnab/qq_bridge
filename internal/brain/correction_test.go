package brain

import (
	"context"
	"testing"
)

func TestFormatFixNeedsReservation(t *testing.T) {
	e, drv, u := newEngineEnv(t, Capabilities{SupportsResume: true, SupportsPerRequestUsage: true}, func(ctx context.Context, req InvokeRequest, _ InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		return InvokeResult{ExternalSessionID: "ext_1", Text: "[沉默]\n其实想说", HasResult: true, NumTurns: 1, UsageKnown: true, Delivered: true}
	})
	u.failCorr = true
	res := e.Run(context.Background(), baseSpec(u))
	if u.corrections != 1 || len(res.Runs) != 1 || len(drv.reqs) != 1 || res.OK {
		t.Fatalf("correction预留次数=%d，运行段=%d，成功=%v；额度拒绝后应不启动 r1", u.corrections, len(res.Runs), res.OK)
	}
}
