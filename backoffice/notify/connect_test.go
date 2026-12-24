package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
)

type pspServer struct {
	openupiv1connect.UnimplementedPspCallbackServiceHandler
	mu   sync.Mutex
	seen []*openupiv1.NotifyStatusRequest
	down bool
}

func (p *pspServer) NotifyStatus(_ context.Context, r *connect.Request[openupiv1.NotifyStatusRequest]) (*connect.Response[openupiv1.NotifyStatusResponse], error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return nil, connect.NewError(connect.CodeUnavailable, nil)
	}
	p.seen = append(p.seen, r.Msg)
	return connect.NewResponse(&openupiv1.NotifyStatusResponse{Header: r.Msg.Header}), nil
}

func TestConnectDelivererReachesAPSPOverHTTP(t *testing.T) {
	psp := &pspServer{}
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewPspCallbackServiceHandler(psp))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	d := NewConnectDeliverer(http.DefaultClient, map[string]string{"psp-alpha": srv.URL})
	e := newEnv(Config{BaseDelay: 1})
	e.hub = New(Config{BaseDelay: 1}, d, e.bus, func() time.Time { return e.now })
	ctx := context.Background()

	psp.down = true
	e.hub.HandleTxnEvent(ctx, msg("t1", 5, ok, "psp-alpha"))
	if e.hub.Pending() != 1 || len(psp.seen) != 0 {
		t.Fatal("an unavailable PSP must leave the notification queued")
	}
	psp.down = false
	e.now = e.now.Add(time.Minute)
	if dl, _, _ := e.hub.RunDue(ctx); dl != 1 {
		t.Fatalf("delivered %d", dl)
	}
	if len(psp.seen) != 1 || psp.seen[0].Seq != 5 || psp.seen[0].State != ok || psp.seen[0].Header.TxnId != "t1" {
		t.Fatalf("%+v", psp.seen)
	}

	// A PSP nobody registered cannot be reached, and ends up dead-lettered.
	e.hub.HandleTxnEvent(ctx, msg("t2", 5, ok, "psp-unknown"))
	if e.hub.Pending() != 1 {
		t.Fatal("should be queued")
	}
}
