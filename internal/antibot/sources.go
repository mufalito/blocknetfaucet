package antibot

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/store"
)

// RezmossProviders is the full production list of 33 cloud/VPN/bot providers
// pulled from rezmoss/cloud-provider-ip-addresses.
var RezmossProviders = []string{
	"aws", "azure", "googlecloud", "digitalocean", "oracle", "linode", "vultr",
	"contabo", "ovhcloud", "hetzner", "leaseweb", "rackspace", "scaleway",
	"upcloud", "gcore", "ibmcloud", "alibaba", "tencent", "huawei", "nhncloud",
	"hostway", "play2go", "gabia", "stormwall", "sucuri", "imperva", "cloudflare",
	"tor", "mullvad", "zscaler", "github", "circleci", "teamcity",
}

const (
	DefaultRezmossBaseURL = "https://raw.githubusercontent.com/rezmoss/cloud-provider-ip-addresses/main"
	DefaultX4BNetBaseURL  = "https://raw.githubusercontent.com/X4BNet/lists_vpn/main"
	DefaultIPAPIBatchURL  = "http://ip-api.com/batch"
	DefaultPX11BaseURL    = "https://www.ip2location.com/download"
	maxIntelFileBytes     = 64 * 1024 * 1024 // 64 MiB cap (PX11 CSV zip)
	maxListFileBytes      = 16 * 1024 * 1024
)

// TXTResolver abstracts DNS TXT lookups for Team Cymru so unit tests can mock DNS.
type TXTResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

type defaultTXTResolver struct{}

func (defaultTXTResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return net.DefaultResolver.LookupTXT(ctx, name)
}

// SourceStatus exposes freshness & staleness of an intel feed in /healthz and admin.
type SourceStatus struct {
	Name        string `json:"name"`
	LastOK      int64  `json:"lastOk"`
	LastAttempt int64  `json:"lastAttempt"`
	LastErr     string `json:"lastErr,omitempty"`
	Entries     int    `json:"entries"`
	Stale       bool   `json:"stale"`
	MaxAgeSec   int64  `json:"maxAgeSec"`
}

func fetchTextLines(ctx context.Context, client *http.Client, targetURL string, maxBytes int64) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Google-Agent; +https://developers.google.com/crawling/docs/crawlers-fetchers/google-agent)")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, targetURL)
	}
	var lines []string
	sc := bufio.NewScanner(io.LimitReader(resp.Body, maxBytes))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return lines, sc.Err()
}

// FetchRezmoss fetches merged IPv4/IPv6 CIDR files for all configured providers
// from rezmoss/cloud-provider-ip-addresses using the verified path layout:
//
//	<base>/<provider>/<provider>_ips_merged_v4.txt
//	<base>/<provider>/<provider>_ips_merged_v6.txt
//
// Returns the collapsed RangeSet, fetched file count, total expected file count,
// and any first error encountered.
func FetchRezmoss(ctx context.Context, client *http.Client, baseURL string, providers []string) (*RangeSet, int, int, error) {
	base := strings.TrimRight(baseURL, "/")
	urls := make([]string, 0, len(providers)*2)
	for _, p := range providers {
		urls = append(urls,
			fmt.Sprintf("%s/%s/%s_ips_merged_v4.txt", base, p, p),
			fmt.Sprintf("%s/%s/%s_ips_merged_v6.txt", base, p, p),
		)
	}
	totalFiles := len(urls)
	if totalFiles == 0 {
		return nil, 0, 0, errors.New("no rezmoss providers configured")
	}

	type fetchResult struct {
		lines []string
		err   error
	}
	jobs := make(chan string, totalFiles)
	for _, u := range urls {
		jobs <- u
	}
	close(jobs)

	results := make(chan fetchResult, totalFiles)
	workers := 8
	if totalFiles < workers {
		workers = totalFiles
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for u := range jobs {
				lines, err := fetchTextLines(ctx, client, u, maxListFileBytes)
				results <- fetchResult{lines: lines, err: err}
			}
		}()
	}
	wg.Wait()
	close(results)

	rs := NewRangeSet()
	fetchedFiles := 0
	var firstErr error
	for res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		fetchedFiles++
		for _, ln := range res.lines {
			rs.AddCIDR(ln)
		}
	}
	rs.Build()
	return rs, fetchedFiles, totalFiles, firstErr
}

// FetchX4BNet fetches X4BNet/lists_vpn CIDR lists (4 files: vpn+datacenter v4/v6)
// and banned ASN lists (input/vpn/ASN.txt and input/datacenter/ASN.txt).
// Returns (rs, cidrOK, cidrTotal, asns, firstErr).
func FetchX4BNet(ctx context.Context, client *http.Client, baseURL string) (*RangeSet, int, int, map[uint32]string, error) {
	base := strings.TrimRight(baseURL, "/")
	rs := NewRangeSet()
	asns := make(map[uint32]string)

	cidrPaths := []string{
		"/output/vpn/ipv4.txt",
		"/output/vpn/ipv6.txt",
		"/output/datacenter/ipv4.txt",
		"/output/datacenter/ipv6.txt",
	}
	cidrOK := 0
	var firstErr error
	for _, p := range cidrPaths {
		lines, err := fetchTextLines(ctx, client, base+p, maxListFileBytes)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		cidrOK++
		for _, ln := range lines {
			rs.AddCIDR(ln)
		}
	}

	asnPaths := []struct {
		path   string
		reason string
	}{
		{"/input/vpn/ASN.txt", "x4bnet:vpn"},
		{"/input/datacenter/ASN.txt", "x4bnet:datacenter"},
	}
	for _, ap := range asnPaths {
		lines, err := fetchTextLines(ctx, client, base+ap.path, maxListFileBytes)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, ln := range lines {
			if asn, ok := parseASNLine(ln); ok {
				asns[asn] = ap.reason
			}
		}
	}

	rs.Build()
	return rs, cidrOK, len(cidrPaths), asns, firstErr
}

func parseASNLine(line string) (uint32, bool) {
	if idx := strings.IndexByte(line, '#'); idx >= 0 {
		line = line[:idx]
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return 0, false
	}
	tok := strings.TrimPrefix(strings.ToUpper(fields[0]), "AS")
	n, err := strconv.ParseUint(tok, 10, 32)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint32(n), true
}

// FetchPX11 downloads IP2Proxy PX11 LITE (ZIP-wrapped CSV or raw CSV) using
// PX11_TOKEN and parses ip_from,ip_to,proxy_type into a ProxyRangeSet.
func FetchPX11(ctx context.Context, client *http.Client, baseURL, token string) (*ProxyRangeSet, error) {
	if token == "" {
		return nil, errors.New("PX11_TOKEN not configured")
	}
	u := fmt.Sprintf("%s?token=%s&file=PX11LITECSV", strings.TrimRight(baseURL, "?"), url.QueryEscape(token))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "bnt-faucet-go/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PX11 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxIntelFileBytes))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("PX11 empty response")
	}

	var csvReader io.Reader
	if len(data) >= 4 && bytes.Equal(data[:4], []byte("PK\x03\x04")) {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("px11 zip: %w", err)
		}
		for _, f := range zr.File {
			if strings.HasSuffix(strings.ToLower(f.Name), ".csv") {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				csvReader = rc
				break
			}
		}
		if csvReader == nil {
			return nil, errors.New("px11 zip contained no CSV file")
		}
	} else {
		csvReader = bytes.NewReader(data)
	}

	return ParsePX11CSV(csvReader)
}

// ParsePX11CSV parses ip_from,ip_to,proxy_type,... CSV rows into a ProxyRangeSet.
func ParsePX11CSV(r io.Reader) (*ProxyRangeSet, error) {
	ps := NewProxyRangeSet()
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true

	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(rec) < 3 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(rec[0]), "ip_from") {
			continue
		}
		pt := strings.ToUpper(strings.TrimSpace(rec[2]))
		if pt == "" || pt == "-" {
			continue
		}
		from, ok1 := ParseDecimalIP(rec[0])
		to, ok2 := ParseDecimalIP(rec[1])
		if ok1 && ok2 {
			ps.Add(from, to, pt)
		}
	}
	ps.Build()
	if ps.Len() == 0 {
		return nil, errors.New("px11 CSV contained 0 valid proxy ranges")
	}
	return ps, nil
}

// LookupIPAPIBatch queries ip-api.com/batch with fields:
// status,message,query,country,countryCode,as,asname,hosting,proxy,domain.
func LookupIPAPIBatch(ctx context.Context, client *http.Client, batchURL string, ips []string, now int64) (map[string]store.IPIntel, error) {
	if len(ips) == 0 {
		return nil, nil
	}
	bodyBytes, _ := json.Marshal(ips)
	u := strings.TrimRight(batchURL, "?") + "?fields=status,message,query,country,countryCode,as,asname,hosting,proxy,domain"
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ip-api batch HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, err
	}

	var items []struct {
		Status      string `json:"status"`
		Message     string `json:"message"`
		Query       string `json:"query"`
		Country     string `json:"country"`
		CountryCode string `json:"countryCode"`
		AS          string `json:"as"`
		ASName      string `json:"asname"`
		Hosting     bool   `json:"hosting"`
		Proxy       bool   `json:"proxy"`
		Domain      string `json:"domain"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}

	out := make(map[string]store.IPIntel, len(items))
	for _, it := range items {
		if it.Status != "success" || it.Query == "" {
			continue
		}
		asn := parseASNPrefix(it.AS)
		cc := strings.ToUpper(strings.TrimSpace(it.CountryCode))
		if len(cc) != 2 && len(it.Country) == 2 {
			cc = strings.ToUpper(it.Country)
		}
		name := strings.TrimSpace(it.ASName)
		if name == "" {
			name = strings.TrimSpace(it.AS)
		}
		out[it.Query] = store.IPIntel{
			IP:          it.Query,
			CountryCode: cc,
			Country:     strings.TrimSpace(it.Country),
			ASN:         asn,
			ASName:      name,
			Hosting:     it.Hosting,
			Proxy:       it.Proxy,
			Domain:      strings.TrimSpace(it.Domain),
			LookedAt:    now,
		}
	}
	return out, nil
}

func parseASNPrefix(asField string) uint32 {
	fields := strings.Fields(asField)
	if len(fields) == 0 {
		return 0
	}
	tok := strings.TrimPrefix(strings.ToUpper(fields[0]), "AS")
	n, err := strconv.ParseUint(tok, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

// LookupCymruASN queries Team Cymru DNS TXT "AS<n>.asn.cymru.com" and returns
// (allocYear, asName, ok). Format: "15169 | US | arin | 2000-03-30 | GOOGLE, US".
func LookupCymruASN(ctx context.Context, resolver TXTResolver, asn uint32) (int, string, bool) {
	if asn == 0 || resolver == nil {
		return 0, "", false
	}
	qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	txts, err := resolver.LookupTXT(qCtx, fmt.Sprintf("AS%d.asn.cymru.com", asn))
	if err != nil || len(txts) == 0 {
		return 0, "", false
	}
	for _, txt := range txts {
		parts := strings.Split(txt, "|")
		if len(parts) < 5 {
			continue
		}
		dateStr := strings.TrimSpace(parts[3])
		name := strings.TrimSpace(parts[4])
		year := 0
		if len(dateStr) >= 4 {
			if y, err := strconv.Atoi(dateStr[:4]); err == nil && y >= 1970 && y <= 2100 {
				year = y
			}
		}
		return year, name, true
	}
	return 0, "", false
}

// LookupCymruOriginASN resolves an IP's origin ASN via Team Cymru DNS
// (origin.asn.cymru.com / origin6.asn.cymru.com) as a lightweight fallback
// instead of scraping bgp.he.net.
func LookupCymruOriginASN(ctx context.Context, resolver TXTResolver, addr netip.Addr) (uint32, bool) {
	if !addr.IsValid() || resolver == nil {
		return 0, false
	}
	addr = addr.Unmap()
	var qname string
	if addr.Is4() {
		b := addr.As4()
		qname = fmt.Sprintf("%d.%d.%d.%d.origin.asn.cymru.com", b[3], b[2], b[1], b[0])
	} else {
		b := addr.As16()
		var nibbles []string
		for i := 15; i >= 0; i-- {
			nibbles = append(nibbles, fmt.Sprintf("%x", b[i]&0x0f), fmt.Sprintf("%x", b[i]>>4))
		}
		qname = strings.Join(nibbles, ".") + ".origin6.asn.cymru.com"
	}

	qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	txts, err := resolver.LookupTXT(qCtx, qname)
	if err != nil || len(txts) == 0 {
		return 0, false
	}
	for _, txt := range txts {
		parts := strings.Split(txt, "|")
		if len(parts) < 1 {
			continue
		}
		asnField := strings.Fields(strings.TrimSpace(parts[0]))
		if len(asnField) > 0 {
			if n, err := strconv.ParseUint(asnField[0], 10, 32); err == nil && n > 0 {
				return uint32(n), true
			}
		}
	}
	return 0, false
}
