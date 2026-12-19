package localproxy

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"redock/platform/database"
	"redock/platform/memory"
)

// A connection over IPv6 used to crash the whole process: the destination
// lookup split "[::1]:port" on ":" and dereferenced a nil proxy.
func TestIPv6ConnectionIsProxied(t *testing.T) {
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	probe.Close()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "backend-ok")
	}))
	defer backend.Close()
	bHost, bPort, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	remotePort, _ := strconv.Atoi(bPort)

	db, err := memory.NewDatabase(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := memory.Register[*LocalProxyItem](db, localProxyTable); err != nil {
		t.Fatal(err)
	}
	database.SetGlobalDB(db)

	free, _ := net.Listen("tcp", "127.0.0.1:0")
	localPort := free.Addr().(*net.TCPAddr).Port
	free.Close()
	if err := memory.Create[*LocalProxyItem](db, localProxyTable, &LocalProxyItem{
		Name: "t", LocalPort: localPort, Host: bHost, RemotePort: remotePort, Timeout: 5,
	}); err != nil {
		t.Fatal(err)
	}

	lp := &LocalProxy{startedList: map[int]StartItem{}}
	go lp.start(localPort)
	defer func() {
		lock.Lock()
		item, ok := lp.startedList[localPort]
		lock.Unlock()
		if ok {
			close(item.CloseSignal)
			item.Listener.Close()
		}
	}()

	var conn net.Conn
	for i := 0; i < 50; i++ {
		if conn, err = net.Dial("tcp6", net.JoinHostPort("::1", strconv.Itoa(localPort))); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status = %d", res.StatusCode)
	}
}
