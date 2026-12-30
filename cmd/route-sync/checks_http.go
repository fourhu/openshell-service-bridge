package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Compare the complete SAN extension. Checking just cert.URIs would miss
// additional identity types, including GeneralNames unknown to crypto/x509.
func soleURI(cert *x509.Certificate, uri string) bool {
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(asn1.ObjectIdentifier{2, 5, 29, 17}) {
			var names []asn1.RawValue
			rest, err := asn1.Unmarshal(ext.Value, &names)
			return err == nil && len(rest) == 0 && len(names) == 1 && names[0].Class == asn1.ClassContextSpecific &&
				names[0].Tag == 6 && !names[0].IsCompound && string(names[0].Bytes) == uri
		}
	}
	return false
}

func checksTLS(host, uri, cert, key, ca string) (*tls.Config, error) {
	pair, err := readIdentity(cert, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	now := time.Now()
	if err != nil || leaf.IsCA || now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) || !slices.Contains(leaf.DNSNames, host) ||
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		return nil, errors.New("invalid checks server certificate")
	}
	roots := x509.NewCertPool()
	pem, err := readCredential(ca)
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid checks client CA")
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair},
		ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
		SessionTicketsDisabled: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.ServerName != host || len(cs.VerifiedChains) == 0 || cs.PeerCertificates[0].IsCA || !soleURI(cs.PeerCertificates[0], uri) ||
				!slices.Contains(cs.PeerCertificates[0].ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
				return errors.New("unexpected checks TLS identity")
			}
			return nil
		},
	}, nil
}

type checksView struct {
	services routes
	expires  time.Time
}

type checksHandler struct {
	host, workspace string
	policy          *checksPolicy
	current         atomic.Pointer[checksView]
	proxy           *http.Transport
}

func newChecksHandler(c config, socket string) *checksHandler {
	return &checksHandler{
		host: c.publicHost, workspace: c.workspaces[0], policy: c.checks,
		proxy: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", socket)
			},
			DisableCompression: true,
			IdleConnTimeout:    30 * time.Second,
		},
	}
}

func (h *checksHandler) server(tc *tls.Config) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Server{Addr: ":8443", Handler: h, TLSConfig: tc, Protocols: protocols,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 230 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		// Do not log fragments of malformed handshakes or requests.
		ErrorLog: log.New(io.Discard, "", 0),
	}
}

func (h *checksHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != h.host || r.Method != http.MethodPost || r.RequestURI != checksPath || r.Proto != "HTTP/1.1" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if len(r.Header.Values("Content-Type")) != 1 || !strings.EqualFold(r.Header.Get("Content-Type"), "application/json") ||
		len(r.Header.Values("X-API-Key")) > 1 || len(r.TransferEncoding) > 0 || r.ContentLength <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, key := range []string{"Upgrade", "Content-Encoding", "Trailer", "Expect", "Te", "Proxy-Connection", "X-HTTP-Method-Override", "X-Method-Override", "X-HTTP-Method"} {
		if len(r.Header.Values(key)) != 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if conn := r.Header.Values("Connection"); len(conn) > 1 || (len(conn) == 1 && !strings.EqualFold(conn[0], "close") && !strings.EqualFold(conn[0], "keep-alive")) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.ContentLength > maxBody {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil || int64(len(body)) != r.ContentLength {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	alias, ok := h.policy.authorize(body)
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	view := h.current.Load()
	key := endpoint{h.workspace, alias, h.policy.Service}
	if view == nil || !time.Now().Before(view.expires) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	target, ok := view.services[key]
	if !ok || (!target.expires.IsZero() && !time.Now().Before(target.expires)) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Construct a fresh request. The caller never supplies the internal authority,
	// a transport address, retry controls, or forwarding/identity headers.
	ctx, cancel := context.WithTimeout(r.Context(), 215*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+checksAuthority(key, target)+checksPath, bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if !target.address.IsValid() {
		// Gateway mTLS POST requires an Origin matching the RDS Host rewrite.
		req.Header.Set("Origin", "https://"+target.host)
	}
	if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := h.proxy.RoundTrip(req)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 && resp.StatusCode < 400 || resp.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}
