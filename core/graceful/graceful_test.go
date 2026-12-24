package graceful

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestAnOpenRequestFinishesAndNoNewOneIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		io.WriteString(w, "done")
	})}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- until(ctx, srv, func(s *http.Server) error { return s.Serve(ln) }, 5*time.Second)
	}()
	got := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			got <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	<-started
	stop()
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			break
		}
		c.Close()
		if i > 200 {
			t.Fatal("still taking connections")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-ended:
		t.Fatalf("stopped with a request open: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	if s := <-got; s != "done" {
		t.Fatalf("the open request got %q", s)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestAServerThatCannotListenSaysSo(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	if err := until(context.Background(), &http.Server{Addr: ln.Addr().String()}, Plain, time.Second); err == nil {
		t.Fatal("no error")
	}
}
