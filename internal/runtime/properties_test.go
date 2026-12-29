package runtime

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-sandbox/internal/proptest"
)

func randToken(r *rand.Rand) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	n := 1 + r.Intn(8)
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[r.Intn(len(chars))]
	}
	return string(b)
}

type chArgsCase struct {
	kernel, initramfs, rootfs string
	memMB, vcpu, cid          int
	vsock, api, serial        string
}

func TestPropertyCloudHypervisorArgs(t *testing.T) {
	proptest.Check(t, "ch-args", 100, func(r *rand.Rand) chArgsCase {
		return chArgsCase{
			kernel:    "/k/" + randToken(r),
			initramfs: "/i/" + randToken(r),
			rootfs:    "/r/" + randToken(r),
			memMB:     128 + r.Intn(4096),
			vcpu:      1 + r.Intn(16),
			cid:       3 + r.Intn(1000),
			vsock:     "/run/" + randToken(r) + "/vsock.sock",
			api:       "/run/" + randToken(r) + "/api.sock",
			serial:    "/run/" + randToken(r) + "/serial.log",
		}
	}, func(in chArgsCase) error {
		args := cloudHypervisorArgs(in.kernel, in.initramfs, in.rootfs, in.memMB, in.vcpu, in.cid, in.vsock, in.api, in.serial)
		joined := strings.Join(args, "\x00")
		checks := []string{
			"--kernel\x00" + in.kernel,
			"--initramfs\x00" + in.initramfs,
			"path=" + in.rootfs + ",image_type=raw",
			"size=" + strconv.Itoa(in.memMB) + "M,shared=on",
			"boot=" + strconv.Itoa(in.vcpu),
			"cid=" + strconv.Itoa(in.cid) + ",socket=" + in.vsock,
			"path=" + in.api,
			"file=" + in.serial,
			"--console\x00off",
		}
		for _, c := range checks {
			if !strings.Contains(joined, c) {
				return proptest.Errorf("args missing %q: %v", c, args)
			}
		}
		return nil
	})
}

type tailCase struct {
	data []byte
	max  int
}

func TestPropertyReadTailReturnsSuffix(t *testing.T) {
	dir := t.TempDir()
	proptest.Check(t, "read-tail", 80, func(r *rand.Rand) tailCase {
		b := make([]byte, r.Intn(4096))
		r.Read(b)
		return tailCase{data: b, max: r.Intn(8192)}
	}, func(in tailCase) error {
		p := filepath.Join(dir, "f")
		if err := os.WriteFile(p, in.data, 0o600); err != nil {
			return err
		}
		got := readTail(p, int64(in.max))
		start := len(in.data) - in.max
		if start < 0 {
			start = 0
		}
		if !bytes.Equal([]byte(got), in.data[start:]) {
			return proptest.Errorf("readTail len=%d want suffix len=%d", len(got), len(in.data)-start)
		}
		return nil
	})
}

type addFSCase struct {
	tag  string
	sock string
}

func TestPropertyAddFSEndpointAndPayload(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan addFSCase, 64)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPut || req.URL.Path != addFSPath {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(req.Body).Decode(&body)
		ch <- addFSCase{tag: body["tag"], sock: body["socket"]}
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	r := &CloudHypervisorRuntime{}
	proptest.Check(t, "add-fs-endpoint", 40, func(rnd *rand.Rand) addFSCase {
		return addFSCase{tag: "workspace", sock: "/run/" + randToken(rnd) + "/fs.sock"}
	}, func(in addFSCase) error {
		if err := r.apiPut(sock, addFSPath, map[string]string{"tag": in.tag, "socket": in.sock}, 2*time.Second); err != nil {
			return proptest.Errorf("apiPut: %v", err)
		}
		select {
		case got := <-ch:
			if got != in {
				return proptest.Errorf("server got %+v want %+v", got, in)
			}
		case <-time.After(time.Second):
			return proptest.Errorf("server did not receive request")
		}
		// The historical wrong endpoint must fail (404), not silently succeed.
		if err := r.apiPut(sock, "/vm.add-fs", map[string]string{"tag": in.tag, "socket": in.sock}, 2*time.Second); err == nil {
			return proptest.Errorf("wrong endpoint /vm.add-fs unexpectedly succeeded")
		}
		return nil
	})
}

func TestPropertyCopyRootfsPreservesBytes(t *testing.T) {
	proptest.Check(t, "copy-rootfs", 10, func(rnd *rand.Rand) []byte {
		b := make([]byte, rnd.Intn(2048))
		rnd.Read(b)
		return b
	}, func(data []byte) error {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.ext4")
		dst := filepath.Join(dir, "dst.ext4")
		if err := os.WriteFile(src, data, 0o600); err != nil {
			return err
		}
		r := &CloudHypervisorRuntime{rootfsImage: src}
		if err := r.copyRootfs(dst); err != nil {
			return proptest.Errorf("copyRootfs: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, data) {
			return proptest.Errorf("copy mismatch: got %d want %d", len(got), len(data))
		}
		return nil
	})
}

func TestPropertyRandHexIsRandomHex(t *testing.T) {
	proptest.Check(t, "rand-hex", 60, func(rnd *rand.Rand) int { return 1 + rnd.Intn(16) }, func(n int) error {
		s := randHex(n)
		if len(s) != n*2 {
			return proptest.Errorf("len=%d want %d", len(s), n*2)
		}
		for _, c := range s {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return proptest.Errorf("non-hex char %q in %q", c, s)
			}
		}
		return nil
	})
}
