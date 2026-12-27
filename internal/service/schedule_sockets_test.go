package service

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const socketOccurrence = "/internal/schedules/11111111-1111-4111-8111-111111111111/occurrences/22222222-2222-4222-8222-222222222222"

func socketRequest(path string) *http.Request {
	body := "{}"
	if path == socketOccurrence {
		body = ""
	}
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Host = "localhost"
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	switch path {
	case addressPath, routeProofPath:
		r.Header.Set(addressHeader, strings.Repeat("a", 64))
	case deliveryAudiencePath:
		r.Header.Set(deliveryAudienceHeader, strings.Repeat("b", 64))
	default:
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("1", 32))
	}
	return r
}

func TestScheduleSocketBoundaries(t *testing.T) {
	for route, proof := range map[string]string{
		addressPath: addressHeader, routeProofPath: routeProofHeader, deliveryAudiencePath: deliveryAudienceHeader,
		socketOccurrence: "", socketOccurrence + "/assignment-request": "",
	} {
		t.Run(route, func(t *testing.T) {
			path, other := audienceSocket, nativeSocket
			if proof == "" {
				path, other = other, path
			}
			r := socketRequest(route)
			r.Header.Set("X-Untrusted", "discard")
			called := 0
			next := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				called++
				if q.Header.Get("X-Untrusted") != "" || q.RequestURI != route {
					t.Fatal("unfiltered request")
				}
				if _, limit := scheduleFrame(path, q); limit == 0 {
					t.Fatal("lost authentication")
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", "2")
				w.Header().Set("X-Private", "discard")
				if proof == routeProofHeader {
					w.Header().Set(proof, strings.Repeat("A", 86))
				} else if proof != "" {
					w.Header().Set(proof, strings.Repeat("c", 64))
				}
				_, _ = w.Write([]byte("{}"))
			})
			deny := httptest.NewRecorder()
			serveScheduleSocket(deny, r, other, next)
			if deny.Code != 403 || called != 0 {
				t.Fatal("crossed roles")
			}
			out := httptest.NewRecorder()
			serveScheduleSocket(out, r, path, next)
			if out.Code != 200 || called != 1 || out.Header().Get("X-Private") != "" || proof != "" && out.Header().Get(proof) == "" {
				t.Fatal("unexpected response")
			}
		})
	}
}

func TestScheduleSocketRejectsFrames(t *testing.T) {
	for _, path := range []string{addressPath, routeProofPath, deliveryAudiencePath, socketOccurrence, socketOccurrence + "/assignment-request"} {
		for _, change := range []func(*http.Request){
			func(r *http.Request) { r.Method = http.MethodGet },
			func(r *http.Request) { r.RequestURI += "?extra" },
			func(r *http.Request) { r.Host = "foreign" },
			func(r *http.Request) { r.Header.Add("Authorization", "Bearer other") },
			func(r *http.Request) { r.Header.Add("Content-Length", "0") },
			func(r *http.Request) { r.Header.Add("Content-Encoding", "gzip") },
			func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
			func(r *http.Request) { r.Header.Set("Expect", "100-continue") },
			func(r *http.Request) {
				r.ContentLength = 16<<20 + 1
				r.Header.Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
			},
		} {
			r := socketRequest(path)
			change(r)
			for _, p := range []string{nativeSocket, audienceSocket} {
				if _, limit := scheduleFrame(p, r); limit != 0 {
					t.Fatalf("accepted %s", path)
				}
			}
		}
	}
	for _, route := range []string{"/health", "/internal/audience/confirm", socketOccurrence + "/output", socketOccurrence + "/",
		strings.Replace(socketOccurrence, "22222222-2222-4222-8222-222222222222", zeroScheduleUUID, 1),
		strings.Replace(socketOccurrence, "22222222-2222-4222-8222-222222222222", "11111111-1111-4111-8111-111111111111", 1)} {
		r := socketRequest(socketOccurrence)
		r.RequestURI, r.URL.Path = route, route
		if _, limit := scheduleFrame(nativeSocket, r); limit != 0 {
			t.Fatal("unexpected native path")
		}
	}
	for _, h := range []string{deliveryAudienceHeader, routeProofHeader, addressHeader} {
		r := socketRequest(addressPath)
		r.Header.Add(h, strings.Repeat("c", 64))
		if _, limit := scheduleFrame(audienceSocket, r); limit != 0 {
			t.Fatal("mixed proof")
		}
	}
}

func TestScheduleSocketNoErrorLeak(t *testing.T) {
	for _, code := range []int{200, 403, 502} {
		out := httptest.NewRecorder()
		serveScheduleSocket(out, socketRequest(routeProofPath), audienceSocket, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "9")
			w.Header().Set(routeProofHeader, "invalid")
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`"private"`))
		}))
		if out.Code != 403 || out.Body.String() != "{}" || out.Header().Get(routeProofHeader) != "" {
			t.Fatal("leaked rejected proof")
		}
	}
}

func TestScheduleSocketPeer(t *testing.T) {
	r := socketRequest(addressPath)
	r.Header.Set("X-Forwarded-For", "127.0.0.1")
	if localScheduleAudience(r) {
		t.Fatal("untrusted TCP")
	}
	r.RemoteAddr = "127.0.0.1:8080"
	if !localScheduleAudience(r) {
		t.Fatal("lost loopback")
	}
	for _, p := range []string{nativeSocket, audienceSocket, "@fake"} {
		addr := &net.UnixAddr{Name: p, Net: "unix"}
		if localScheduleAudience(r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, addr))) != (p == audienceSocket) {
			t.Fatal("wrong listener")
		}
	}
}

type fakeSocketFile struct {
	os.FileInfo
	st   syscall.Stat_t
	mode os.FileMode
}

func (f fakeSocketFile) Mode() os.FileMode { return f.mode }
func (f fakeSocketFile) Sys() any          { return &f.st }

func TestScheduleSocketOwnership(t *testing.T) {
	for _, mode := range []os.FileMode{os.ModeDir | os.ModeSetgid | 0750, os.ModeSocket | 0660} {
		valid := fakeSocketFile{st: syscall.Stat_t{Uid: 44, Gid: 55, Nlink: 1}, mode: mode}
		if gid, ok := socketOwner(valid, 44, mode); !ok || gid != 55 {
			t.Fatal("valid owner")
		}
		for _, mutate := range []func(*fakeSocketFile){
			func(f *fakeSocketFile) { f.st.Uid = 0 },
			func(f *fakeSocketFile) { f.st.Gid = 0 },
			func(f *fakeSocketFile) { f.mode |= 0001 },
			func(f *fakeSocketFile) { f.mode ^= os.ModeSetgid },
			func(f *fakeSocketFile) { f.mode = os.ModeSymlink | 0750 },
		} {
			f := valid
			mutate(&f)
			if _, ok := socketOwner(f, 44, mode); ok {
				t.Fatal("unsafe ownership")
			}
		}
	}
}

func TestScheduleSocketFlag(t *testing.T) {
	for _, flag := range []string{"", "0", "1", "true"} {
		t.Setenv("ORPHEUS_MATTERMOST_SCHEDULE_SOCKETS", flag)
		closeAll, err := StartScheduleSockets(http.NewServeMux(), nil)
		if flag == "" || flag == "0" {
			if err != nil {
				t.Fatal(err)
			}
			closeAll()
		} else if err == nil {
			t.Fatal("missing registry or invalid flag")
		}
	}
}

func TestScheduleSocketRequiresAllRoutes(t *testing.T) {
	mux := http.NewServeMux()
	h := http.NotFoundHandler()
	mux.Handle("/", h)
	const native = "/internal/schedules/{schedule}/occurrences/{occurrence}"
	for _, route := range []string{addressPath, routeProofPath, deliveryAudiencePath, native, native + "/assignment-request"} {
		if scheduleRoutesPresent(mux) {
			t.Fatal("accepted incomplete mux")
		}
		mux.Handle("POST "+route, h)
	}
	if !scheduleRoutesPresent(mux) {
		t.Fatal("missing approved routes")
	}
}

func TestScheduleSocketLimits(t *testing.T) {
	for path, max := range map[string]int{addressPath: 16384, routeProofPath: 16384, deliveryAudiencePath: 4096, socketOccurrence + "/assignment-request": 16 << 20} {
		role := audienceSocket
		if strings.HasPrefix(path, socketOccurrence) {
			role = nativeSocket
		}
		for _, n := range []int{max, max + 1} {
			r := socketRequest(path)
			r.ContentLength = int64(n)
			r.Header.Set("Content-Length", strconv.Itoa(n))
			if _, limit := scheduleFrame(role, r); (limit != 0) != (n == max) {
				t.Fatalf("bad limit %s %d", path, n)
			}
		}
	}
}
