package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	audienceSocket         = "/run/orpheus-mm-schedule-audience/witness.sock"
	nativeSocket           = "/run/orpheus-mm-native-witness/witness.sock"
	addressPath            = "/internal/schedule-audience/v1"
	routeProofPath         = "/internal/schedule-route-proof/v2"
	deliveryAudiencePath   = "/internal/v1/schedule-delivery/audience"
	addressHeader          = "X-Orpheus-Schedule-Audience"
	routeProofHeader       = "X-Orpheus-Route-Signature"
	deliveryAudienceHeader = "X-Schedule-Delivery-MAC"
	addressBodyLimit       = 16384
	addressTimeout         = 4 * time.Second
	scheduleUUID           = "[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"
	zeroScheduleUUID       = "00000000-0000-0000-0000-000000000000"
)

var (
	nativeRequest     = regexp.MustCompile("^/internal/schedules/(" + scheduleUUID + ")/occurrences/(" + scheduleUUID + ")(/assignment-request)?$")
	nativeBearer      = regexp.MustCompile("^Bearer [a-zA-Z0-9]{32,128}$")
	socketMAC         = regexp.MustCompile("^[0-9a-f]{64}$")
	socketSignature   = regexp.MustCompile("^[a-zA-Z0-9_-]{85}[AQgw]$")
	errScheduleSocket = errors.New("unconfirmed Mattermost schedule socket")
)

func localScheduleAudience(r *http.Request) bool {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(*net.UnixAddr); ok {
		return a.Net == "unix" && a.Name == audienceSocket
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && peer.Addr().IsLoopback()
}

type scheduleEndpoint struct {
	path        string
	dir, socket os.FileInfo
	gid         uint32
	listener    *net.UnixListener
	server      *http.Server
}

func socketOwner(info os.FileInfo, uid int, mode os.FileMode) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uid <= 0 || int(st.Uid) != uid || st.Gid == 0 || info.Mode() != mode || (mode&os.ModeSocket != 0 && st.Nlink != 1) {
		return 0, false
	}
	return st.Gid, true
}

func (e *scheduleEndpoint) current() bool {
	for path, initial := range map[string]os.FileInfo{filepath.Dir(e.path): e.dir, e.path: e.socket} {
		info, err := os.Lstat(path)
		if err != nil || !os.SameFile(info, initial) {
			return false
		}
		if gid, ok := socketOwner(info, os.Geteuid(), initial.Mode()); !ok || gid != e.gid {
			return false
		}
	}
	return true
}

func (e *scheduleEndpoint) close() {
	if e.server != nil {
		_ = e.server.Close()
	}
	if e.listener == nil {
		return
	}
	_ = e.listener.Close()
	if e.socket != nil {
		if info, err := os.Lstat(e.path); err == nil && os.SameFile(info, e.socket) {
			_ = os.Remove(e.path)
		}
	}
}

func (e *scheduleEndpoint) bind() error {
	// Never unlink an existing socket, including a stale one.
	if _, err := os.Lstat(e.path); !os.IsNotExist(err) {
		return errScheduleSocket
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: e.path, Net: "unix"})
	if err != nil {
		return errScheduleSocket
	}
	l.SetUnlinkOnClose(false)
	e.listener = l
	info, err := os.Lstat(e.path)
	if err != nil || info.Mode().Type() != os.ModeSocket {
		return errScheduleSocket
	}
	gid, ok := socketOwner(info, os.Geteuid(), info.Mode())
	if !ok || gid != e.gid {
		return errScheduleSocket
	}
	e.socket = info
	if os.Chmod(e.path, 0660) != nil {
		return errScheduleSocket
	}
	updated, err := os.Lstat(e.path)
	if err != nil || !os.SameFile(info, updated) || updated.Mode() != os.ModeSocket|0660 {
		return errScheduleSocket
	}
	e.socket = updated
	if !e.current() {
		return errScheduleSocket
	}
	return nil
}

func scheduleRoutesPresent(mux *http.ServeMux) bool {
	const native = "/internal/schedules/{schedule}/occurrences/{occurrence}"
	for _, path := range []string{addressPath, routeProofPath, deliveryAudiencePath, native, native + "/assignment-request"} {
		req, err := http.NewRequest(http.MethodPost, path, nil)
		if err != nil {
			return false
		}
		if _, pattern := mux.Handler(req); pattern != "POST "+path {
			return false
		}
	}
	return true
}

// StartScheduleSockets shares the existing mux, including its replay cache.
// Bind both endpoints before accepting any requests.
func StartScheduleSockets(handler http.Handler, failures chan<- error) (func(), error) {
	switch os.Getenv("ORPHEUS_MATTERMOST_SCHEDULE_SOCKETS") {
	case "", "0":
		return func() {}, nil
	case "1":
	default:
		return nil, errScheduleSocket
	}
	mux, ok := handler.(*http.ServeMux)
	if !ok || os.Geteuid() == 0 {
		return nil, errScheduleSocket
	}
	if !scheduleRoutesPresent(mux) {
		return nil, errScheduleSocket
	}
	endpoints := []*scheduleEndpoint{{path: audienceSocket}, {path: nativeSocket}}
	for _, e := range endpoints {
		dir := filepath.Dir(e.path)
		canonical, err := filepath.EvalSymlinks(dir)
		if err != nil || canonical != dir {
			return nil, errScheduleSocket
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, errScheduleSocket
		}
		gid, ok := socketOwner(info, os.Geteuid(), os.ModeDir|os.ModeSetgid|0750)
		if !ok {
			return nil, errScheduleSocket
		}
		e.dir, e.gid = info, gid
	}
	if endpoints[0].gid == endpoints[1].gid {
		return nil, errScheduleSocket
	}
	closeAll := sync.OnceFunc(func() {
		for _, e := range endpoints {
			e.close()
		}
	})
	for _, e := range endpoints {
		if err := e.bind(); err != nil {
			closeAll()
			return nil, err
		}
		budget := addressTimeout
		if e.path == nativeSocket {
			budget = 40 * time.Second
		}
		e.server = &http.Server{ReadTimeout: min(budget, 8*time.Second), WriteTimeout: budget, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !endpoints[0].current() || !endpoints[1].current() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), budget)
			defer cancel()
			serveScheduleSocket(w, r.WithContext(ctx), e.path, mux)
		})}
		e.server.SetKeepAlivesEnabled(false)
	}
	for _, e := range endpoints {
		go func() {
			if err := e.server.Serve(e.listener); !errors.Is(err, http.ErrServerClosed) {
				closeAll()
				failures <- errScheduleSocket
			}
		}()
	}
	return closeAll, nil
}

func singleHeader(h http.Header, name, value string) bool {
	values := h.Values(name)
	return len(values) == 1 && values[0] == value
}

// The two callers have disjoint routes. Only forward the protocol headers.
func scheduleFrame(path string, r *http.Request) (string, int) {
	h := r.Header
	if r.Method != http.MethodPost || r.RequestURI != r.URL.Path || r.Host != "localhost" ||
		len(r.TransferEncoding) != 0 || h.Values("Transfer-Encoding") != nil || h.Values("Content-Encoding") != nil ||
		h.Values("Expect") != nil || r.ContentLength < 0 || (r.ContentLength != 0 || h.Values("Content-Length") != nil) &&
		!singleHeader(h, "Content-Length", strconv.FormatInt(r.ContentLength, 10)) {
		return "", 0
	}
	media := singleHeader(h, "Content-Type", "application/json")
	if path == nativeSocket {
		m := nativeRequest.FindStringSubmatch(r.RequestURI)
		if h.Values("Idempotency-Key") != nil || h.Values(addressHeader) != nil || h.Values(deliveryAudienceHeader) != nil || h.Values(routeProofHeader) != nil ||
			m == nil || m[1] == m[2] || m[1] == zeroScheduleUUID || m[2] == zeroScheduleUUID ||
			len(h.Values("Authorization")) != 1 || !nativeBearer.MatchString(h.Get("Authorization")) {
			return "", 0
		}
		if m[3] == "" && r.ContentLength == 0 {
			return "", 8 << 20
		}
		if m[3] != "" && media && r.ContentLength > 0 && r.ContentLength <= 16<<20 {
			return "", 1024
		}
		return "", 0
	}
	if path != audienceSocket || !media || r.ContentLength <= 0 || r.ContentLength > addressBodyLimit ||
		h.Values("Authorization") != nil || h.Values(routeProofHeader) != nil {
		return "", 0
	}
	switch r.RequestURI {
	case addressPath, routeProofPath:
		if len(h.Values(addressHeader)) == 1 && socketMAC.MatchString(h.Get(addressHeader)) && h.Values(deliveryAudienceHeader) == nil {
			if r.RequestURI == routeProofPath {
				return routeProofHeader, addressBodyLimit
			}
			return addressHeader, addressBodyLimit
		}
	case deliveryAudiencePath:
		if r.ContentLength <= 4096 && len(h.Values(deliveryAudienceHeader)) == 1 && socketMAC.MatchString(h.Get(deliveryAudienceHeader)) && h.Values(addressHeader) == nil {
			return deliveryAudienceHeader, addressBodyLimit
		}
	}
	return "", 0
}

type scheduleReply struct {
	header        http.Header
	status, limit int
	body          bytes.Buffer
}

func (s *scheduleReply) Header() http.Header { return s.header }
func (s *scheduleReply) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
}
func (s *scheduleReply) Write(p []byte) (int, error) {
	s.WriteHeader(http.StatusOK)
	if len(p) > s.limit-s.body.Len() {
		s.status = http.StatusForbidden
		return 0, errScheduleSocket
	}
	return s.body.Write(p)
}

func serveScheduleSocket(w http.ResponseWriter, r *http.Request, path string, next http.Handler) {
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	deny := func() { w.WriteHeader(http.StatusForbidden); _, _ = w.Write([]byte("{}")) }
	proof, limit := scheduleFrame(path, r)
	if limit == 0 {
		deny()
		return
	}
	key := "Authorization"
	if path == audienceSocket {
		key = addressHeader
		if proof == deliveryAudienceHeader {
			key = proof
		}
	}
	r.Header = http.Header{http.CanonicalHeaderKey(key): {r.Header.Get(key)}}
	if r.ContentLength > 0 {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
	}
	out := &scheduleReply{header: make(http.Header), limit: limit}
	next.ServeHTTP(out, r)
	raw := out.body.Bytes()
	if r.Context().Err() != nil || out.status != http.StatusOK || !json.Valid(raw) || !singleHeader(out.header, "Content-Type", "application/json") {
		deny()
		return
	}
	if proof != "" {
		pattern := socketMAC
		if proof == routeProofHeader {
			pattern = socketSignature
		}
		for _, field := range []string{addressHeader, routeProofHeader, deliveryAudienceHeader} {
			if field != proof && out.header.Values(field) != nil {
				deny()
				return
			}
		}
		if out.header.Values("Transfer-Encoding") != nil || out.header.Values("Content-Encoding") != nil || len(out.header.Values(proof)) != 1 || !pattern.MatchString(out.header.Get(proof)) ||
			!singleHeader(out.header, "Content-Length", strconv.Itoa(len(raw))) {
			deny()
			return
		}
		w.Header().Set(proof, out.header.Get(proof))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = w.Write(raw)
}
