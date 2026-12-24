package cellrouter_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	openupiv1 "github.com/ayushks1ngh/npci/api/gen/openupi/v1"
	"github.com/ayushks1ngh/npci/api/gen/openupi/v1/openupiv1connect"
	"github.com/ayushks1ngh/npci/core/txnid"
	"github.com/ayushks1ngh/npci/switch/cellrouter"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// fakeCell answers every RPC with a header naming itself, and remembers what it
// was sent, so a test can see which cell a call reached and what arrived.
type fakeCell struct {
	openupiv1connect.UnimplementedSwitchServiceHandler
	name string
	mu   sync.Mutex
	got  []string // procedures
	hdr  http.Header
	fail error
}

func (f *fakeCell) note(proc string, h http.Header) {
	f.mu.Lock()
	f.got = append(f.got, proc)
	f.hdr = h.Clone()
	f.mu.Unlock()
}

func (f *fakeCell) reply(in *openupiv1.Header) *openupiv1.Header {
	return &openupiv1.Header{TxnId: in.GetTxnId(), MsgId: in.GetMsgId(), ParticipantId: f.name}
}

func (f *fakeCell) Pay(_ context.Context, r *connect.Request[openupiv1.PayRequest]) (*connect.Response[openupiv1.PayResponse], error) {
	f.note("Pay", r.Header())
	if f.fail != nil {
		return nil, f.fail
	}
	return connect.NewResponse(&openupiv1.PayResponse{Header: f.reply(r.Msg.Header), Code: openupiv1.ResponseCode_RESPONSE_CODE_OK,
		State: openupiv1.TxnState_TXN_STATE_SUCCESS}), nil
}
func (f *fakeCell) GetTxnStatus(_ context.Context, r *connect.Request[openupiv1.GetTxnStatusRequest]) (*connect.Response[openupiv1.GetTxnStatusResponse], error) {
	f.note("GetTxnStatus", r.Header())
	return connect.NewResponse(&openupiv1.GetTxnStatusResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) Collect(_ context.Context, r *connect.Request[openupiv1.CollectRequest]) (*connect.Response[openupiv1.CollectResponse], error) {
	f.note("Collect", r.Header())
	return connect.NewResponse(&openupiv1.CollectResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) RespondCollect(_ context.Context, r *connect.Request[openupiv1.RespondCollectRequest]) (*connect.Response[openupiv1.RespondCollectResponse], error) {
	f.note("RespondCollect", r.Header())
	return connect.NewResponse(&openupiv1.RespondCollectResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) GetCollectStatus(_ context.Context, r *connect.Request[openupiv1.GetCollectStatusRequest]) (*connect.Response[openupiv1.GetCollectStatusResponse], error) {
	f.note("GetCollectStatus", r.Header())
	return connect.NewResponse(&openupiv1.GetCollectStatusResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) CreateMandate(_ context.Context, r *connect.Request[openupiv1.CreateMandateRequest]) (*connect.Response[openupiv1.CreateMandateResponse], error) {
	f.note("CreateMandate", r.Header())
	return connect.NewResponse(&openupiv1.CreateMandateResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) RespondMandate(_ context.Context, r *connect.Request[openupiv1.RespondMandateRequest]) (*connect.Response[openupiv1.RespondMandateResponse], error) {
	f.note("RespondMandate", r.Header())
	return connect.NewResponse(&openupiv1.RespondMandateResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) ExecuteMandate(_ context.Context, r *connect.Request[openupiv1.ExecuteMandateRequest]) (*connect.Response[openupiv1.ExecuteMandateResponse], error) {
	f.note("ExecuteMandate", r.Header())
	return connect.NewResponse(&openupiv1.ExecuteMandateResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) RevokeMandate(_ context.Context, r *connect.Request[openupiv1.RevokeMandateRequest]) (*connect.Response[openupiv1.RevokeMandateResponse], error) {
	f.note("RevokeMandate", r.Header())
	return connect.NewResponse(&openupiv1.RevokeMandateResponse{Header: f.reply(r.Msg.Header)}), nil
}
func (f *fakeCell) GetMandate(_ context.Context, r *connect.Request[openupiv1.GetMandateRequest]) (*connect.Response[openupiv1.GetMandateResponse], error) {
	f.note("GetMandate", r.Header())
	return connect.NewResponse(&openupiv1.GetMandateResponse{Header: f.reply(r.Msg.Header)}), nil
}

func serveURL(t *testing.T, h openupiv1connect.SwitchServiceHandler) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(openupiv1connect.NewSwitchServiceHandler(h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func serve(t *testing.T, h openupiv1connect.SwitchServiceHandler) openupiv1connect.SwitchServiceClient {
	t.Helper()
	return openupiv1connect.NewSwitchServiceClient(http.DefaultClient, serveURL(t, h))
}

// serveRouter puts a router behind a test server and returns its URL.
func serveRouter(t *testing.T, r *cellrouter.Router) string {
	t.Helper()
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

func idIn(t *testing.T, cell txnid.Cell) string {
	t.Helper()
	id, err := txnid.New(cell, time.Now(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

func hdr(id string) *openupiv1.Header {
	return &openupiv1.Header{ApiVersion: "v1", TxnId: id, MsgId: "m1"}
}

// world: cells 1 and 2 behind one router, with a client in front.
func world(t *testing.T) (client openupiv1connect.SwitchServiceClient, c1, c2 *fakeCell) {
	t.Helper()
	c1, c2 = &fakeCell{name: "cell-1"}, &fakeCell{name: "cell-2"}
	r, err := cellrouter.New(map[txnid.Cell]string{1: serveURL(t, c1), 2: serveURL(t, c2)}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return openupiv1connect.NewSwitchServiceClient(http.DefaultClient, serveRouter(t, r)), c1, c2
}

func TestEveryCallGoesToTheCellNamedInItsTransactionId(t *testing.T) {
	client, _, _ := world(t)
	ctx := context.Background()
	for cell, want := range map[txnid.Cell]string{1: "cell-1", 2: "cell-2"} {
		h := hdr(idIn(t, cell))
		calls := map[string]func() (string, error){
			"Pay": func() (string, error) {
				r, err := client.Pay(ctx, connect.NewRequest(&openupiv1.PayRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"GetTxnStatus": func() (string, error) {
				r, err := client.GetTxnStatus(ctx, connect.NewRequest(&openupiv1.GetTxnStatusRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"Collect": func() (string, error) {
				r, err := client.Collect(ctx, connect.NewRequest(&openupiv1.CollectRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"RespondCollect": func() (string, error) {
				r, err := client.RespondCollect(ctx, connect.NewRequest(&openupiv1.RespondCollectRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"GetCollectStatus": func() (string, error) {
				r, err := client.GetCollectStatus(ctx, connect.NewRequest(&openupiv1.GetCollectStatusRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"CreateMandate": func() (string, error) {
				r, err := client.CreateMandate(ctx, connect.NewRequest(&openupiv1.CreateMandateRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"RespondMandate": func() (string, error) {
				r, err := client.RespondMandate(ctx, connect.NewRequest(&openupiv1.RespondMandateRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"ExecuteMandate": func() (string, error) {
				r, err := client.ExecuteMandate(ctx, connect.NewRequest(&openupiv1.ExecuteMandateRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"RevokeMandate": func() (string, error) {
				r, err := client.RevokeMandate(ctx, connect.NewRequest(&openupiv1.RevokeMandateRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
			"GetMandate": func() (string, error) {
				r, err := client.GetMandate(ctx, connect.NewRequest(&openupiv1.GetMandateRequest{Header: h}))
				return r.Msg.GetHeader().GetParticipantId(), err
			},
		}
		for name, call := range calls {
			got, err := func() (s string, err error) {
				defer func() {
					if r := recover(); r != nil {
						err = errors.New("nil response")
					}
				}()
				return call()
			}()
			if err != nil || got != want {
				t.Errorf("%s for a cell-%d id: reached %q, err %v; want %q", name, cell, got, err, want)
			}
		}
	}
}

func TestTheMessageAndHeadersArriveUntouched(t *testing.T) {
	client, c1, c2 := world(t)
	req := connect.NewRequest(&openupiv1.PayRequest{Header: hdr(idIn(t, 2)), PayerVpa: "a@x", PayeeVpa: "b@y",
		Amount: &openupiv1.Amount{MinorUnits: 12345, Currency: "INR"}, EncryptedPinBlock: []byte("pin")})
	req.Header().Set("X-Trace", "abc")
	resp, err := client.Pay(context.Background(), req)
	if err != nil || resp.Msg.Header.MsgId != "m1" || resp.Msg.State != openupiv1.TxnState_TXN_STATE_SUCCESS {
		t.Fatalf("%+v %v", resp, err)
	}
	if len(c1.got) != 0 || len(c2.got) != 1 {
		t.Fatalf("cell 1 saw %v, cell 2 saw %v", c1.got, c2.got)
	}
	if c2.hdr.Get("X-Trace") != "abc" {
		t.Fatalf("a caller header was dropped: %v", c2.hdr)
	}
}

// "Not found" would tell a PSP that the payment does not exist, and let it be paid again.
func TestAnIdForACellNotBehindTheRouterIsUnavailableNotNotFoundAndReachesNoCell(t *testing.T) {
	client, c1, c2 := world(t)
	_, err := client.Pay(context.Background(), connect.NewRequest(&openupiv1.PayRequest{Header: hdr(idIn(t, 9))}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("got %v", err)
	}
	if len(c1.got)+len(c2.got) != 0 {
		t.Fatalf("a call for an unknown cell reached a cell: %v %v", c1.got, c2.got)
	}
}

func TestAMalformedIdIsTheCallersErrorAndReachesNoCell(t *testing.T) {
	client, c1, c2 := world(t)
	for _, bad := range []string{"", "nope", "ZZZZ1111222233334444555566667777"} {
		_, err := client.Pay(context.Background(), connect.NewRequest(&openupiv1.PayRequest{Header: hdr(bad)}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%q: got %v", bad, err)
		}
	}
	if len(c1.got)+len(c2.got) != 0 {
		t.Fatalf("a malformed id reached a cell")
	}
}

func TestACellsErrorPassesThroughAndTheOtherCellKeepsWorking(t *testing.T) {
	client, c1, _ := world(t)
	c1.fail = connect.NewError(connect.CodeUnavailable, errors.New("cell 1 is down"))
	_, err := client.Pay(context.Background(), connect.NewRequest(&openupiv1.PayRequest{Header: hdr(idIn(t, 1))}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("cell 1's error was not passed on: %v", err)
	}
	// One cell down does not stop payments in the other.
	resp, err := client.Pay(context.Background(), connect.NewRequest(&openupiv1.PayRequest{Header: hdr(idIn(t, 2))}))
	if err != nil || resp.Msg.Header.ParticipantId != "cell-2" {
		t.Fatalf("cell 2: %+v %v", resp, err)
	}
}

func TestRetriesLandOnTheSameCell(t *testing.T) {
	client, c1, c2 := world(t)
	h := hdr(idIn(t, 1))
	for i := 0; i < 3; i++ {
		if _, err := client.Pay(context.Background(), connect.NewRequest(&openupiv1.PayRequest{Header: h})); err != nil {
			t.Fatal(err)
		}
	}
	if len(c1.got) != 3 || len(c2.got) != 0 {
		t.Fatalf("a retried payment moved cells: %v %v", c1.got, c2.got)
	}
}

func TestCellsAreListedInOrder(t *testing.T) {
	r, err := cellrouter.New(map[txnid.Cell]string{5: "http://a", 2: "http://b", 9: "http://c"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Cells()
	if len(got) != 3 || got[0] != 2 || got[1] != 5 || got[2] != 9 {
		t.Fatalf("%v", got)
	}
}

func TestNewRejectsBadURLs(t *testing.T) {
	for _, u := range []string{"", "switch-1:8080", "/just/a/path"} {
		if _, err := cellrouter.New(map[txnid.Cell]string{1: u}, nil, nil); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

// recorder is a cell that keeps the raw bytes it was sent and answers with fixed bytes and headers.
type recorder struct {
	body   []byte
	header http.Header
	path   string
	status int
	reply  []byte
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.body, _ = io.ReadAll(req.Body)
	r.header, r.path = req.Header.Clone(), req.URL.Path
	w.Header().Set("Content-Type", "application/proto")
	w.Header().Set("X-Openupi-Sig", "cell-signature")
	w.WriteHeader(r.status)
	w.Write(r.reply)
}

func rawRouter(t *testing.T) (url string, cell *recorder) {
	t.Helper()
	cell = &recorder{status: 200, reply: []byte{0x0a, 0x01, 0x78, 0xff, 0x00}} // not even valid proto: it must pass through as it is
	srv := httptest.NewServer(cell)
	t.Cleanup(srv.Close)
	r, err := cellrouter.New(map[txnid.Cell]string{1: srv.URL}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return serveRouter(t, r), cell
}

func rawPost(t *testing.T, url, path, ct string, body []byte, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", url+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// What a signature covers must arrive and come back byte for byte, including
// bytes that are not a message the router could re-encode.
func TestBodiesAndAnswersPassThroughByteForByte(t *testing.T) {
	url, cell := rawRouter(t)
	req := &openupiv1.PayRequest{Header: hdr(idIn(t, 1)), PayerVpa: "a@x"}
	body, _ := proto.Marshal(req)
	// Append an unknown field a re-encoder would drop.
	body = protowire.AppendString(protowire.AppendTag(body, 99, protowire.BytesType), "unknown")
	resp, got := rawPost(t, url, "/openupi.v1.SwitchService/Pay", "application/proto", body,
		map[string]string{"X-Openupi-Key": "psp-1", "X-Openupi-Sig": "psp-signature", "X-Openupi-Time": "123"})
	if !bytes.Equal(cell.body, body) {
		t.Fatalf("the cell saw different bytes")
	}
	if cell.path != "/openupi.v1.SwitchService/Pay" || cell.header.Get("X-Openupi-Sig") != "psp-signature" || cell.header.Get("X-Openupi-Key") != "psp-1" || cell.header.Get("X-Openupi-Time") != "123" {
		t.Fatalf("path or signature headers changed: %s %v", cell.path, cell.header)
	}
	if resp.StatusCode != 200 || !bytes.Equal(got, cell.reply) || resp.Header.Get("X-Openupi-Sig") != "cell-signature" {
		t.Fatalf("the answer changed: %d %x %v", resp.StatusCode, got, resp.Header)
	}
}

func TestAnErrorStatusFromACellIsReturnedAsItCame(t *testing.T) {
	url, cell := rawRouter(t)
	cell.status, cell.reply = 412, []byte(`{"code":"failed_precondition","message":"x"}`)
	body, _ := proto.Marshal(&openupiv1.PayRequest{Header: hdr(idIn(t, 1))})
	resp, got := rawPost(t, url, "/openupi.v1.SwitchService/Pay", "application/proto", body, nil)
	if resp.StatusCode != 412 || string(got) != string(cell.reply) || resp.Header.Get("X-Openupi-Sig") != "cell-signature" {
		t.Fatalf("%d %s %v", resp.StatusCode, got, resp.Header)
	}
}

func TestJSONRequestsAreRoutedToo(t *testing.T) {
	url, cell := rawRouter(t)
	id := idIn(t, 1)
	for _, body := range []string{`{"header":{"txnId":"` + id + `"}}`, `{"header":{"txn_id":"` + id + `"}}`} {
		cell.body = nil
		rawPost(t, url, "/openupi.v1.SwitchService/Pay", "application/json; charset=utf-8", []byte(body), nil)
		if string(cell.body) != body {
			t.Errorf("%s not forwarded", body)
		}
	}
}

func TestUnroutableRequests(t *testing.T) {
	url, cell := rawRouter(t)
	good, _ := proto.Marshal(&openupiv1.PayRequest{Header: hdr(idIn(t, 1))})
	noHeader, _ := proto.Marshal(&openupiv1.PayRequest{PayerVpa: "a@x"})
	truncated := good[:len(good)-3]
	for name, tc := range map[string]struct {
		path, ct string
		body     []byte
		want     int
	}{
		"no header":          {"/openupi.v1.SwitchService/Pay", "application/proto", noHeader, 400},
		"truncated message":  {"/openupi.v1.SwitchService/Pay", "application/proto", truncated, 400},
		"empty body":         {"/openupi.v1.SwitchService/Pay", "application/proto", nil, 400},
		"json not json":      {"/openupi.v1.SwitchService/Pay", "application/json", []byte("{"), 400},
		"streaming":          {"/openupi.v1.SwitchService/Pay", "application/connect+proto", good, 415},
		"grpc":               {"/openupi.v1.SwitchService/Pay", "application/grpc", good, 415},
		"another service":    {"/openupi.v1.BankService/Debit", "application/proto", good, 404},
		"outside the prefix": {"/healthz", "application/proto", good, 404},
		"too large":          {"/openupi.v1.SwitchService/Pay", "application/proto", bytes.Repeat([]byte{0}, 5<<20), 413},
	} {
		resp, _ := rawPost(t, url, tc.path, tc.ct, tc.body, nil)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d, want %d", name, resp.StatusCode, tc.want)
		}
	}
	if resp, err := http.Get(url + "/openupi.v1.SwitchService/Pay"); err != nil || resp.StatusCode != 404 {
		t.Errorf("GET: %v %v", resp, err)
	}
	if cell.body != nil {
		t.Fatal("an unroutable request reached a cell")
	}
}

func TestADownCellIsUnavailableAndTheOtherCellKeepsWorking(t *testing.T) {
	up := &recorder{status: 200, reply: []byte("ok")}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	r, _ := cellrouter.New(map[txnid.Cell]string{1: deadURL, 2: srv.URL}, nil, nil)
	url := serveRouter(t, r)
	client := openupiv1connect.NewSwitchServiceClient(http.DefaultClient, url)
	_, err := client.Pay(context.Background(), connect.NewRequest(&openupiv1.PayRequest{Header: hdr(idIn(t, 1))}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("a down cell must read as Unavailable (a lost reply to the caller): %v", err)
	}
	body, _ := proto.Marshal(&openupiv1.PayRequest{Header: hdr(idIn(t, 2))})
	if resp, _ := rawPost(t, url, "/openupi.v1.SwitchService/Pay", "application/proto", body, nil); resp.StatusCode != 200 {
		t.Fatalf("cell 2: %d", resp.StatusCode)
	}
}

func TestHeaderFieldParsingPicksTheLastOccurrence(t *testing.T) {
	// Two header fields: protobuf says the last one wins (for messages, merged; txn_id is a plain string, so last wins).
	first, _ := proto.Marshal(&openupiv1.Header{TxnId: idIn(t, 1)})
	second, _ := proto.Marshal(&openupiv1.Header{TxnId: idIn(t, 2)})
	var body []byte
	body = protowire.AppendBytes(protowire.AppendTag(body, 1, protowire.BytesType), first)
	body = protowire.AppendBytes(protowire.AppendTag(body, 1, protowire.BytesType), second)
	var want openupiv1.PayRequest
	if err := proto.Unmarshal(body, &want); err != nil {
		t.Fatal(err)
	}
	c1, c2 := &recorder{status: 200}, &recorder{status: 200}
	s1, s2 := httptest.NewServer(c1), httptest.NewServer(c2)
	t.Cleanup(s1.Close)
	t.Cleanup(s2.Close)
	r, _ := cellrouter.New(map[txnid.Cell]string{1: s1.URL, 2: s2.URL}, nil, nil)
	rawPost(t, serveRouter(t, r), "/openupi.v1.SwitchService/Pay", "application/proto", body, nil)
	// The cell chosen must be the one the receiving switch will decode.
	wantCell := txnid.Cell(1)
	if id, _ := txnid.Parse(want.Header.TxnId); id.Cell() == 2 {
		wantCell = 2
	}
	if (wantCell == 1 && c1.body == nil) || (wantCell == 2 && c2.body == nil) {
		t.Fatalf("routed to a different cell than the message's own txn_id says (%d)", wantCell)
	}
}

// Two header fields merge: txn_id from the first, msg_id from the second. The
// router must pick the cell the receiving switch will decode.
func TestRepeatedHeaderFieldsAreMergedLikeAParserDoes(t *testing.T) {
	first, _ := proto.Marshal(&openupiv1.Header{TxnId: idIn(t, 2)})
	second, _ := proto.Marshal(&openupiv1.Header{MsgId: "m9"}) // no txn_id
	var body []byte
	body = protowire.AppendBytes(protowire.AppendTag(body, 1, protowire.BytesType), first)
	body = protowire.AppendBytes(protowire.AppendTag(body, 1, protowire.BytesType), second)
	var decoded openupiv1.PayRequest
	if err := proto.Unmarshal(body, &decoded); err != nil || decoded.Header.TxnId == "" {
		t.Fatalf("test setup: %v %+v", err, decoded.Header)
	}
	c1, c2 := &recorder{status: 200}, &recorder{status: 200}
	s1, s2 := httptest.NewServer(c1), httptest.NewServer(c2)
	t.Cleanup(s1.Close)
	t.Cleanup(s2.Close)
	r, _ := cellrouter.New(map[txnid.Cell]string{1: s1.URL, 2: s2.URL}, nil, nil)
	rawPost(t, serveRouter(t, r), "/openupi.v1.SwitchService/Pay", "application/proto", body, nil)
	if c2.body == nil || c1.body != nil {
		t.Fatalf("the merged txn_id names cell 2, but cell 1 saw %v and cell 2 saw %v", c1.body != nil, c2.body != nil)
	}
}
