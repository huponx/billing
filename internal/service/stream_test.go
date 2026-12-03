package service

import (
	"context"
	"testing"
	"time"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/notifyclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

type fakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan *billingv1.StreamEventsResponse
}

func (f *fakeStream) Context() context.Context { return f.ctx }
func (f *fakeStream) Send(m *billingv1.StreamEventsResponse) error {
	f.sent <- m
	return nil
}

func TestStreamEvents(t *testing.T) {
	bus := testBus(t)
	e := newEnv(t)
	e.svc = New(e.st, e.fake, WithBus(bus))
	owner, ctx := e.user("owner")
	ws := e.family(owner)
	_, sctx := e.user("stranger")

	// a non-member gets NOT_FOUND
	st := &fakeStream{ctx: sctx, sent: make(chan *billingv1.StreamEventsResponse, 8)}
	if got := apperror.From(e.svc.StreamEvents(&billingv1.StreamEventsRequest{WorkspaceId: ws}, st)).Code; got != codes.NotFound {
		t.Errorf("non-member: %v", got)
	}

	cctx, cancel := context.WithCancel(ctx)
	st = &fakeStream{ctx: cctx, sent: make(chan *billingv1.StreamEventsResponse, 8)}
	done := make(chan error, 1)
	go func() { done <- e.svc.StreamEvents(&billingv1.StreamEventsRequest{WorkspaceId: ws}, st) }()
	select {
	case m := <-st.sent:
		if !m.Ready {
			t.Fatalf("first message %+v, want ready", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no ready message")
	}
	if _, err := e.svc.CreateBill(ctx, createBill(ws, 1000)); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-st.sent:
		if m.Entity != EntityBills {
			t.Fatalf("message %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not end")
	}
}

// Without Redis the stream is refused (the client retries later); the rest of the service works.
func TestStreamEventsWithoutBus(t *testing.T) {
	e := newEnv(t)
	owner, ctx := e.user("owner")
	ws := e.family(owner)
	st := &fakeStream{ctx: ctx, sent: make(chan *billingv1.StreamEventsResponse, 1)}
	if got := apperror.From(e.svc.StreamEvents(&billingv1.StreamEventsRequest{WorkspaceId: ws}, st)).Code; got != codes.Unavailable {
		t.Errorf("no bus: %v", got)
	}
}

// ---- the notification of a bill given to someone ----

type fakeSender struct{ got chan notifyclient.Request }

func (f *fakeSender) Notify(_ context.Context, r notifyclient.Request) (notifyclient.Result, error) {
	f.got <- r
	return notifyclient.Result{}, nil
}

func (f *fakeSender) expect(t *testing.T) notifyclient.Request {
	t.Helper()
	select {
	case r := <-f.got:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("no notification")
		return notifyclient.Request{}
	}
}

func (f *fakeSender) none(t *testing.T) {
	t.Helper()
	select {
	case r := <-f.got:
		t.Fatalf("unexpected notification %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
}
