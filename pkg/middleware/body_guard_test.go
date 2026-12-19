package middleware_test

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"redock/pkg/configs"
	"redock/pkg/middleware"

	"github.com/gofiber/fiber/v2"
)

func startBodyApp(t *testing.T) string {
	t.Helper()
	app := fiber.New(configs.FiberConfig())
	middleware.FiberMiddleware(app)
	app.Post("/api/v1/echo", func(c *fiber.Ctx) error {
		var v map[string]any
		if err := c.BodyParser(&v); err != nil {
			return c.Status(400).SendString(err.Error())
		}
		return c.JSON(v)
	})
	app.Post("/api/v1/backups/upload", func(c *fiber.Ctx) error {
		fh, err := c.FormFile("file")
		if err != nil {
			return c.Status(400).SendString(err.Error())
		}
		return c.SendString(fmt.Sprint(fh.Size))
	})
	app.Get("/panic", func(c *fiber.Ctx) error { panic("boom") })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	return ln.Addr().String()
}

// A client that announces a 1 GiB body and sends only the start is turned away
// at once, and the server does not allocate the announced size.
func TestHugeBodyIsRefusedBeforeReading(t *testing.T) {
	addr := startBodyApp(t)
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// fasthttp pre-reads at most 8 KiB of a streamed body; send that much.
	fmt.Fprintf(conn, "POST /api/v1/echo HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", 1<<30-1024)
	_, _ = conn.Write(bytes.Repeat([]byte("x"), 8<<10))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != fiber.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", res.StatusCode)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 64<<20 {
		t.Errorf("heap grew by %d MiB for one request", grew>>20)
	}
}

func TestNormalAndUploadBodiesStillWork(t *testing.T) {
	addr := startBodyApp(t)
	res, err := http.Post("http://"+addr+"/api/v1/echo", "application/json", strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), `"a":1`) {
		t.Fatalf("echo = %d %s", res.StatusCode, body)
	}

	// 20 MiB upload: over the normal limit, fine on the upload route.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "b.tar.gz")
	_, _ = fw.Write(bytes.Repeat([]byte("x"), 20<<20))
	_ = mw.Close()
	res, err = http.Post("http://"+addr+"/api/v1/backups/upload", mw.FormDataContentType(), bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != fmt.Sprint(20<<20) {
		t.Fatalf("upload = %d %s", res.StatusCode, body)
	}

	// The same 20 MiB to a normal route is refused.
	res, err = http.Post("http://"+addr+"/api/v1/echo", mw.FormDataContentType(), bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != fiber.StatusRequestEntityTooLarge {
		t.Fatalf("20 MiB to echo = %d, want 413", res.StatusCode)
	}
}

// A panicking handler answers 500 and the server keeps serving.
func TestHandlerPanicDoesNotKillServer(t *testing.T) {
	addr := startBodyApp(t)
	res, err := http.Get("http://" + addr + "/panic")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 500 {
		t.Fatalf("panic route = %d, want 500", res.StatusCode)
	}
	res, err = http.Post("http://"+addr+"/api/v1/echo", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("after panic = %d", res.StatusCode)
	}
}
