package gocachelru

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCachePinsReturnedPathsUntilClose(t *testing.T) {
	prevGrace := defaultEvictGraceWindow
	defaultEvictGraceWindow = 0
	t.Cleanup(func() { defaultEvictGraceWindow = prevGrace })

	dir := t.TempDir()
	cache, err := New(dir, 50)
	if err != nil {
		t.Fatal(err)
	}
	first := cache.put(Request{ID: 1, Command: "put", ActionID: []byte("aaaa"), OutputID: []byte("out-a"), BodySize: 40}, bytes.Repeat([]byte("a"), 40))
	if first.Err != "" {
		t.Fatal(first.Err)
	}
	time.Sleep(20 * time.Millisecond)
	second := cache.put(Request{ID: 2, Command: "put", ActionID: []byte("bbbb"), OutputID: []byte("out-b"), BodySize: 40}, bytes.Repeat([]byte("b"), 40))
	if second.Err != "" {
		t.Fatal(second.Err)
	}
	if raw, err := os.ReadFile(first.DiskPath); err != nil || len(raw) != 40 {
		t.Fatalf("first live pin lost: %v", err)
	}
	if raw, err := os.ReadFile(second.DiskPath); err != nil || len(raw) != 40 {
		t.Fatalf("second live pin lost: %v", err)
	}
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := New(dir, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	got := next.get(Request{ID: 3, Command: "get", ActionID: []byte("aaaa")})
	if !got.Miss {
		t.Fatalf("oldest unpinned object was not evicted: %+v", got)
	}
	kept := next.get(Request{ID: 4, Command: "get", ActionID: []byte("bbbb")})
	if kept.Miss || kept.Size != 40 {
		t.Fatalf("newest object lost: %+v", kept)
	}

}

func TestDiskPathRemainsReadableAfterCloseForGoPackages(t *testing.T) {
	dir := t.TempDir()
	firstBody := bytes.Repeat([]byte("a"), 40)
	secondBody := bytes.Repeat([]byte("b"), 40)

	c, err := New(dir, 50)
	if err != nil {
		t.Fatal(err)
	}
	putResp := c.put(Request{ID: 1, Command: "put", ActionID: []byte("aaaa"), OutputID: []byte("out-a"), BodySize: 40}, firstBody)
	if putResp.Err != "" {
		t.Fatal(putResp.Err)
	}
	getResp := c.get(Request{ID: 2, Command: "get", ActionID: []byte("aaaa")})
	if getResp.Miss || getResp.Err != "" {
		t.Fatalf("get failed: %+v", getResp)
	}
	if !filepath.IsAbs(putResp.DiskPath) || filepath.Dir(putResp.DiskPath) != filepath.Join(dir, "objects") {
		t.Fatalf("put DiskPath not in objects/: %q", putResp.DiskPath)
	}
	if getResp.DiskPath != putResp.DiskPath {
		t.Fatalf("get DiskPath %q != put DiskPath %q", getResp.DiskPath, putResp.DiskPath)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// A second go/packages subprocess puts another oversized object within the grace window.
	next, err := New(dir, 50)
	if err != nil {
		t.Fatal(err)
	}
	secondPut := next.put(Request{ID: 3, Command: "put", ActionID: []byte("bbbb"), OutputID: []byte("out-b"), BodySize: 40}, secondBody)
	if secondPut.Err != "" {
		t.Fatal(secondPut.Err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(getResp.DiskPath)
	if err != nil || !bytes.Equal(raw, firstBody) {
		t.Fatalf("DiskPath unreadable after Close + sibling put: err=%v len=%d", err, len(raw))
	}
}

func TestServeProtocolGetPutClose(t *testing.T) {
	dir := t.TempDir()
	var stdin bytes.Buffer
	putReq, err := json.Marshal(Request{ID: 1, Command: "put", ActionID: []byte("key"), OutputID: []byte("out"), BodySize: 4})
	if err != nil {
		t.Fatal(err)
	}
	stdin.Write(putReq)
	stdin.WriteByte('\n')
	body, err := json.Marshal(base64.StdEncoding.EncodeToString([]byte("data")))
	if err != nil {
		t.Fatal(err)
	}
	stdin.Write(body)
	stdin.WriteByte('\n')
	getReq, err := json.Marshal(Request{ID: 2, Command: "get", ActionID: []byte("key")})
	if err != nil {
		t.Fatal(err)
	}
	stdin.Write(getReq)
	stdin.WriteByte('\n')
	closeReq, err := json.Marshal(Request{ID: 3, Command: "close"})
	if err != nil {
		t.Fatal(err)
	}
	stdin.Write(closeReq)
	stdin.WriteByte('\n')

	var stdout bytes.Buffer
	if err := Serve(&stdin, &stdout, filepath.Join(dir, "cache"), 1<<20); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&stdout)
	var hello Response
	if err := dec.Decode(&hello); err != nil {
		t.Fatal(err)
	}
	if hello.ID != 0 || len(hello.KnownCommands) != 3 {
		t.Fatalf("hello = %+v", hello)
	}
	var put Response
	if err := dec.Decode(&put); err != nil {
		t.Fatal(err)
	}
	if put.Err != "" || put.DiskPath == "" {
		t.Fatalf("put = %+v", put)
	}
	var get Response
	if err := dec.Decode(&get); err != nil {
		t.Fatal(err)
	}
	if get.Miss || get.Size != 4 {
		t.Fatalf("get = %+v", get)
	}
	var closed Response
	if err := dec.Decode(&closed); err != nil && err != io.EOF {
		t.Fatal(err)
	}
}

func TestConcurrentClientsAndImmutableActionReplacement(t *testing.T) {
	dir := t.TempDir()
	a, err := New(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := New(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	first := a.put(Request{ID: 1, ActionID: []byte("same"), OutputID: []byte("one"), BodySize: 3}, []byte("one"))
	if first.Err != "" {
		t.Fatal(first.Err)
	}
	second := b.put(Request{ID: 2, ActionID: []byte("same"), OutputID: []byte("two"), BodySize: 3}, []byte("two"))
	if second.Err != "" {
		t.Fatal(second.Err)
	}
	if raw, err := os.ReadFile(first.DiskPath); err != nil || string(raw) != "one" {
		t.Fatalf("immutable first path: %s %v", raw, err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(first.DiskPath); err != nil || string(raw) != "one" {
		t.Fatalf("another client removed live pin: %s %v", raw, err)
	}
}
func TestRejectBodySizeMismatch(t *testing.T) {
	c, err := New(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, size := range []int64{-1, 1, 4, MaxObjectBytes + 1} {
		got := c.put(Request{ID: 1, ActionID: []byte("key"), OutputID: []byte("out"), BodySize: size}, []byte("abc"))
		if got.Err == "" {
			t.Fatalf("accepted size %d", size)
		}
	}
}
func TestCacheConcurrentRequests(t *testing.T) {
	c, err := New(t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := c.put(Request{ID: int64(i), ActionID: []byte{byte(i)}, OutputID: []byte{byte(i)}, BodySize: 3}, []byte("abc"))
			if r.Err != "" {
				t.Errorf("put: %s", r.Err)
			}
		}(i)
	}
	wg.Wait()
}
func TestRecoverAbandonedPins(t *testing.T) {
	dir := t.TempDir()
	a, err := New(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	first := a.put(Request{ID: 1, ActionID: []byte("a"), OutputID: []byte("a"), BodySize: 3}, []byte("abc"))
	if first.Err != "" {
		t.Fatal(first.Err)
	}
	// Model an exited process: the OS lock closes without protocol close.
	a.clientLock.Close()
	a.lock.Close()
	b, err := New(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err = os.Stat(a.pins); !os.IsNotExist(err) {
		t.Fatalf("abandoned pin directory remains: %v", err)
	}
	if _, err = os.Stat(first.DiskPath); err != nil {
		t.Fatalf("shared object lost on abandoned pin sweep: %v", err)
	}
}
func TestCacheGetMissesOnCorruptActionAndHealsTruncatedObject(t *testing.T) {
	dir := t.TempDir()
	c, err := New(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	actionID := []byte("action-heal")
	body := []byte("compiled-artifact-payload")
	first := c.put(Request{ID: 1, ActionID: actionID, OutputID: []byte("out-1"), BodySize: int64(len(body))}, body)
	if first.Err != "" {
		t.Fatal(first.Err)
	}

	// Simulate a truncated object file (for example after sudden power loss).
	if err := os.WriteFile(first.DiskPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.get(Request{ID: 2, ActionID: actionID}); !got.Miss {
		t.Fatalf("expected miss on truncated object, got %+v", got)
	}

	// Re-putting the exact same content must atomically replace the truncated object.
	healed := c.put(Request{ID: 3, ActionID: actionID, OutputID: []byte("out-1"), BodySize: int64(len(body))}, body)
	if healed.Err != "" {
		t.Fatalf("heal put failed: %s", healed.Err)
	}
	got := c.get(Request{ID: 4, ActionID: actionID})
	if got.Miss || got.Size != int64(len(body)) {
		t.Fatalf("expected hit after heal, got %+v", got)
	}
	data, err := os.ReadFile(got.DiskPath)
	if err != nil || string(data) != string(body) {
		t.Fatalf("healed object bytes = %q err=%v, want %q", data, err, body)
	}

	// Zero-filled or truncated action metadata must also degrade cleanly to a miss.
	if err := os.WriteFile(c.actionPath(actionID), make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.get(Request{ID: 5, ActionID: actionID}); !got.Miss {
		t.Fatalf("expected miss on zeroed action metadata, got %+v", got)
	}
}
func BenchmarkCachePut(b *testing.B) {
	c, err := New(b.TempDir(), 16<<20)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	body := bytes.Repeat([]byte("a"), 32<<10)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := c.put(Request{ID: int64(i), ActionID: []byte("key"), OutputID: []byte("out"), BodySize: int64(len(body))}, body)
		if r.Err != "" {
			b.Fatal(r.Err)
		}
	}
}
