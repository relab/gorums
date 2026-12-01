//go:build !integration

package servers

import (
	"context"
	"testing"

	"google.golang.org/grpc"
)

// TestBufconnStartDialRacesSecondStart verifies that a dial, as issued by the
// DialOptions dialer from a background gRPC connection attempt, is safe while
// a second Start adds its listeners. Run it with -race.
func TestBufconnStartDialRacesSecondStart(t *testing.T) {
	_, stop1 := Start(t, 1, func(int) ServerIface { return grpc.NewServer() })
	t.Cleanup(func() { stop1() })

	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			default:
			}
			// Same step as the dialer returned by DialOptions(t).
			if c, err := globalBufconnRegistry.dial(context.Background(), "127.0.0.1:1"); err == nil {
				c.Close()
			}
		}
	}()
	_, stop2 := Start(t, 200, func(int) ServerIface { return grpc.NewServer() })
	close(done)
	<-finished
	t.Cleanup(func() { stop2() })
}

// TestBufconnListenFuncKeepsOpenAddress verifies that an open listener keeps
// its address, and stays reachable at it, while later listeners use every
// other address once.
func TestBufconnListenFuncKeepsOpenAddress(t *testing.T) {
	listen := ListenFunc(t)
	first, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	addr := first.Addr().String()
	for i := range numPorts {
		lis, err := listen()
		if err != nil {
			t.Fatalf("listener %d: %v", i+1, err)
		}
		if got := lis.Addr().String(); got == addr {
			t.Fatalf("listener %d has address %s of an open listener", i+1, got)
		}
		lis.Close()
	}

	accepted := make(chan error, 1)
	go func() {
		conn, err := first.Accept()
		if err == nil {
			conn.Close()
		}
		accepted <- err
	}()
	conn, err := globalBufconnRegistry.dial(t.Context(), addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	conn.Close()
	if err := <-accepted; err != nil {
		t.Errorf("first listener did not accept the connection to %s: %v", addr, err)
	}
}

// TestBufconnRegistryAddresses verifies that listen returns an error when
// every address has an open listener, that a closed listener frees its
// address, and that dial returns an error for a closed listener's address.
func TestBufconnRegistryAddresses(t *testing.T) {
	r := newBufconnRegistry(2)
	lis1, err := r.listen()
	if err != nil {
		t.Fatal(err)
	}
	defer lis1.Close()
	lis2, err := r.listen()
	if err != nil {
		t.Fatal(err)
	}
	if lis1.Addr().String() == lis2.Addr().String() {
		t.Fatalf("two open listeners have address %s", lis1.Addr())
	}
	if lis, err := r.listen(); err == nil {
		lis.Close()
		t.Errorf("listen = %s; want an error with every address in use", lis.Addr())
	}

	lis2.Close()
	if conn, err := r.dial(t.Context(), lis2.Addr().String()); err == nil {
		conn.Close()
		t.Errorf("dial %s succeeded; want an error for a closed listener", lis2.Addr())
	}
	lis3, err := r.listen()
	if err != nil {
		t.Fatalf("listen after Close: %v", err)
	}
	defer lis3.Close()
	if got, want := lis3.Addr().String(), lis2.Addr().String(); got != want {
		t.Errorf("listen after Close = %s; want the freed address %s", got, want)
	}
	// A second Close of the old listener leaves the new listener at its address.
	lis2.Close()
	accepted := make(chan error, 1)
	go func() {
		conn, err := lis3.Accept()
		if err == nil {
			conn.Close()
		}
		accepted <- err
	}()
	conn, err := r.dial(t.Context(), lis3.Addr().String())
	if err != nil {
		t.Fatalf("dial %s: %v", lis3.Addr(), err)
	}
	conn.Close()
	if err := <-accepted; err != nil {
		t.Errorf("listener did not accept the connection to %s: %v", lis3.Addr(), err)
	}
}
