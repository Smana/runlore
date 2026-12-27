// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A request a follower proxies arrives from the follower's address, so the
// follower also names the client, and proves that a replica said so: any caller
// can send these headers.
const (
	clientHeader      = "X-Runlore-Client"
	clientProofHeader = "X-Runlore-Client-Proof" // "<unix seconds>:<hex HMAC>"

	// proofMaxSkew bounds the age of a proof, and the clock drift between pods.
	proofMaxSkew = 2 * time.Minute
)

type clientKey struct{}

// clientHost is the host a failed authentication counts against: the one a
// replica proved, else the direct peer.
func clientHost(r *http.Request) string {
	if h, ok := r.Context().Value(clientKey{}).(string); ok {
		return h
	}
	return remoteHost(r.RemoteAddr)
}

// proofKey derives the proof key from every shared secret, or returns nil when
// there is none. All of them, so that whoever can forge a proof already holds
// each token the guard protects and cannot use it to guess one.
func proofKey(secrets []string) []byte {
	mac := hmac.New(sha256.New, []byte("runlore/forwarded-client/v1"))
	found := false
	for _, s := range secrets {
		// Length-prefixed, so that no two lists of secrets share a key.
		_, _ = mac.Write([]byte(strconv.Itoa(len(s)) + ":" + s))
		found = found || s != ""
	}
	if !found {
		return nil
	}
	return mac.Sum(nil)
}

func clientMAC(key []byte, ts, host string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(ts + "\n" + host))
	return hex.EncodeToString(mac.Sum(nil))
}

// setClient replaces whatever client the caller claimed with host and its proof.
func (f *Forward) setClient(h http.Header, host string) {
	h.Del(clientHeader)
	h.Del(clientProofHeader)
	key := proofKey(f.Secrets)
	if key == nil {
		return
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	h.Set(clientHeader, host)
	h.Set(clientProofHeader, ts+":"+clientMAC(key, ts, host))
}

// withClient attaches the forwarded client to r when its proof holds.
func (f *Forward) withClient(r *http.Request) *http.Request {
	host := r.Header.Get(clientHeader)
	ts, sum, ok := strings.Cut(r.Header.Get(clientProofHeader), ":")
	key := proofKey(f.Secrets)
	if !ok || host == "" || key == nil || !hmac.Equal([]byte(sum), []byte(clientMAC(key, ts, host))) {
		return r
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(sec, 0)).Abs() > proofMaxSkew {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), clientKey{}, host))
}
