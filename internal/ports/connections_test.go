package ports

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"
)

func TestConnectionTablesCountOnlyAcceptedConnections(t *testing.T) {
	lsof := "p101\nf4\nn127.0.0.1:50001->127.0.0.1:8080\np202\nf5\nn127.0.0.1:8080->127.0.0.1:50001\nf6\nn[::1]:18080->[::1]:50002\nf7\nn127.0.0.1:8080\n"
	if got := countLsof(lsof, 8080); got != 1 {
		t.Fatalf("lsof connections = %d, want 1", got)
	}
	proc := `  sl  local_address rem_address   st tx_queue rx_queue
   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000
   1: 0100007F:1F90 0100007F:C351 01 00000000:00000000
   2: 0100007F:C351 0100007F:1F90 01 00000000:00000000
   3: 0100007F:1F90 0100007F:C353 06 00000000:00000000
`
	if got := countProcTCP(proc, 8080); got != 1 {
		t.Fatalf("proc connections = %d, want 1", got)
	}
}

func TestConnectionsFollowARealSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local inference does not run on Windows")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	expect := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got, err := Connections(context.Background(), port)
			if err != nil {
				t.Fatal(err)
			}
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("connections = %d, want %d", got, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	expect(0)
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	expect(1)
	_ = accepted.Close()
	_ = client.Close()
	expect(0)
}
