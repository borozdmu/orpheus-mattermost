package service

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"testing"
)

func TestScheduleSocketUsesOriginalWitness(t *testing.T) {
	h, _, _, q, keys := addressFixture(t, "cxassist")
	mux := http.NewServeMux()
	mux.Handle("POST "+addressPath, h)
	socket := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr := &net.UnixAddr{Name: audienceSocket, Net: "unix"}
		r.RemoteAddr = "@"
		r.Header.Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
		serveScheduleSocket(w, r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, addr)), audienceSocket, mux)
	})
	if askAddress(socket, keys.response, q, nil).Code != http.StatusForbidden {
		t.Fatal("accepted wrong key")
	}
	answer := askAddress(socket, keys.request, q, nil)
	if answer.Code != http.StatusOK || answer.Header().Get(addressHeader) != testAddressMAC(keys.response, "response", answer.Body.Bytes()) {
		t.Fatal("invalid signed response")
	}
	if askAddress(mux, keys.request, q, nil).Code != http.StatusForbidden {
		t.Fatal("replay over TCP")
	}
}
