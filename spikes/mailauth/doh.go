package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/mjl-/adns"
	"github.com/mjl-/mox/dns"
)

// doh resolves over HTTPS, for networks where only HTTP leaves the machine.
// Lookups the checks do not need are left to the embedded nil interface.
type doh struct {
	dns.Resolver
}

func newDoH() dns.Resolver { return doh{} }

const (
	typeA    = 1
	typeMX   = 15
	typeTXT  = 16
	typeAAAA = 28

	rcodeOK       = 0
	rcodeNXDomain = 3
)

func (doh) query(ctx context.Context, name string, typ int) ([]string, adns.Result, error) {
	u := "https://dns.google/resolve?" + url.Values{"name": {name}, "type": {fmt.Sprint(typ)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, adns.Result{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, adns.Result{}, &adns.DNSError{Err: err.Error(), Name: name, IsTemporary: true}
	}
	defer resp.Body.Close()
	var reply struct {
		Status int
		AD     bool
		Answer []struct {
			Type int
			Data string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return nil, adns.Result{}, &adns.DNSError{Err: resp.Status, Name: name, IsTemporary: true}
	}
	res := adns.Result{Authentic: reply.AD}
	if reply.Status != rcodeOK && reply.Status != rcodeNXDomain {
		return nil, res, &adns.DNSError{Err: fmt.Sprintf("rcode %d", reply.Status), Name: name, IsTemporary: true}
	}
	var data []string
	for _, a := range reply.Answer {
		if a.Type == typ {
			data = append(data, a.Data)
		}
	}
	if len(data) == 0 {
		return nil, res, &adns.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return data, res, nil
}

func (d doh) LookupTXT(ctx context.Context, name string) ([]string, adns.Result, error) {
	return d.query(ctx, name, typeTXT)
}

func (doh) LookupAddr(_ context.Context, addr string) ([]string, adns.Result, error) {
	return nil, adns.Result{}, &adns.DNSError{Err: "reverse lookups are not supported", Name: addr, IsTemporary: true}
}

func (d doh) LookupIP(ctx context.Context, network, host string) ([]net.IP, adns.Result, error) {
	types := map[string][]int{"ip": {typeA, typeAAAA}, "ip4": {typeA}, "ip6": {typeAAAA}}[network]
	var ips []net.IP
	var res adns.Result
	var last error
	for _, typ := range types {
		data, r, err := d.query(ctx, host, typ)
		if err != nil {
			last = err
			continue
		}
		res = r
		for _, s := range data {
			ips = append(ips, net.ParseIP(s))
		}
	}
	if len(ips) == 0 {
		return nil, res, last
	}
	return ips, res, nil
}

func (d doh) LookupMX(ctx context.Context, name string) ([]*net.MX, adns.Result, error) {
	data, res, err := d.query(ctx, name, typeMX)
	if err != nil {
		return nil, res, err
	}
	var mxs []*net.MX
	for _, s := range data {
		var mx net.MX
		if _, err := fmt.Sscan(s, &mx.Pref, &mx.Host); err != nil {
			return nil, res, fmt.Errorf("mx record %q: %w", strings.TrimSpace(s), err)
		}
		mxs = append(mxs, &mx)
	}
	return mxs, res, nil
}
