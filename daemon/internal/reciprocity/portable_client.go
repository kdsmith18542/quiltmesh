package reciprocity

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultPortableRedeemTimeout = 10 * time.Second
	MaxPortableRedeemTimeout     = 60 * time.Second
	MaxPortableRedeemResponse    = 64 << 10
)

var (
	ErrPortableRedeemUnavailable   = errors.New("reciprocity: portable issuer unavailable")
	ErrPortableIssuerNotConfigured = errors.New("reciprocity: no portable issuer configured")
)

// PortableRedeemClientConfig configures a strict TLS-only client for the
// portable receipt redemption endpoint.
type PortableRedeemClientConfig struct {
	// URL is an HTTPS issuer base URL (endpoint /v1/receipts/redeem is
	// appended) or the full HTTPS redemption endpoint. Userinfo, queries,
	// fragments and non-HTTPS URLs are rejected.
	URL     string
	HTTP    *http.Client
	Timeout time.Duration
}

// PortableRedeemClient submits signed receipt bundles to one pinned issuer
// endpoint and validates the metadata-only response against the submitted
// bundle. It never reveals prompts/content (receipts contain none).
type PortableRedeemClient struct {
	endpoint string
	http     *http.Client
	timeout  time.Duration
}

// NewPortableRedeemClient validates the issuer URL/client config.
func NewPortableRedeemClient(cfg PortableRedeemClientConfig) (*PortableRedeemClient, error) {
	if strings.TrimSpace(cfg.URL) != cfg.URL || cfg.URL == "" {
		return nil, ErrInvalidWalletConfig
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, ErrInvalidWalletConfig
	}
	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		path = PortableReceiptIssuePath
	} else if !strings.HasSuffix(path, PortableReceiptIssuePath) {
		return nil, ErrInvalidWalletConfig
	}
	u.Path = path
	u.RawPath = ""
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultPortableRedeemTimeout
	}
	if timeout < 100*time.Millisecond || timeout > MaxPortableRedeemTimeout {
		return nil, ErrInvalidWalletConfig
	}
	base := cfg.HTTP
	if base == nil {
		base = &http.Client{Transport: http.DefaultTransport}
	}
	// Copy only transport behavior; reject redirects and ignore caller cookies
	// so an issuer cannot redirect a redemption request elsewhere.
	client := &http.Client{
		Transport:     base.Transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &PortableRedeemClient{endpoint: u.String(), http: client, timeout: timeout}, nil
}

func validateRedeemResult(res ReceiptRedeemResult, expectedIDs []string) error {
	if res.ReceiptCount < 1 || res.ReceiptCount > MaxBundleReceipts || res.ReceiptCount != len(res.ReceiptIDs) ||
		len(res.ReceiptIDs) != len(expectedIDs) {
		return errors.New("invalid redemption receipt count")
	}
	expected := make(map[string]bool, len(expectedIDs))
	for _, id := range expectedIDs {
		expected[id] = true
	}
	seen := make(map[string]bool, len(res.ReceiptIDs))
	for _, id := range res.ReceiptIDs {
		if !portableStateReceiptID(id) || !expected[id] || seen[id] {
			return errors.New("invalid redemption receipt ids")
		}
		seen[id] = true
	}
	if len(res.UnitsByKind) == 0 {
		return errors.New("missing redemption units")
	}
	for kind, units := range res.UnitsByKind {
		if !validKinds[kind] || units == 0 {
			return errors.New("invalid redemption units")
		}
	}
	if math.IsNaN(res.Weighted) || math.IsInf(res.Weighted, 0) || res.Weighted < 0 ||
		math.IsNaN(res.Credited) || math.IsInf(res.Credited, 0) || res.Credited < 0 ||
		res.Credited > res.Weighted+1e-9 {
		return errors.New("invalid redemption credit values")
	}
	return nil
}

// Redeem submits one signed bundle and returns the issuer's metadata-only
// result after verifying that its receipt IDs/units match the submitted
// bundle. Non-2xx responses map to typed errors without echoing body text.
func (c *PortableRedeemClient) Redeem(ctx context.Context, req ReceiptRedeemRequest) (ReceiptRedeemResult, error) {
	if c == nil || c.http == nil || c.endpoint == "" {
		return ReceiptRedeemResult{}, ErrInvalidWalletConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req.V != ReceiptBundleVersion || len(req.Bundle) == 0 || len(req.Bundle) > MaxReceiptBundleBytes ||
		len(req.DeviceKey) != ed25519.PublicKeySize || allZeroBytes(req.DeviceKey) ||
		len(req.Signature) != ed25519.SignatureSize {
		return ReceiptRedeemResult{}, ErrPortableRequest
	}
	bundle, err := UnmarshalReceiptBundle(req.Bundle)
	if err != nil {
		return ReceiptRedeemResult{}, ErrInvalidBundle
	}
	expectedIDs := make([]string, 0, len(bundle.Receipts))
	expectedUnits := map[string]uint64{}
	for _, sr := range bundle.Receipts {
		r, id, verr := sr.Verify()
		if verr != nil {
			return ReceiptRedeemResult{}, ErrInvalidBundle
		}
		expectedIDs = append(expectedIDs, id)
		expectedUnits[r.Kind] += r.Units
	}
	body, err := json.Marshal(req)
	if err != nil || len(body) == 0 || len(body) > MaxPortableRequestBytes {
		return ReceiptRedeemResult{}, ErrPortableRequest
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return ReceiptRedeemResult{}, ErrInvalidWalletConfig
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Cache-Control", "no-store")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		if reqCtx.Err() != nil {
			return ReceiptRedeemResult{}, reqCtx.Err()
		}
		return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusUnsupportedMediaType:
			return ReceiptRedeemResult{}, ErrPortableRejected
		case http.StatusConflict:
			return ReceiptRedeemResult{}, ErrBundleSpent
		case http.StatusServiceUnavailable:
			return ReceiptRedeemResult{}, ErrPortableIssuerBusy
		case http.StatusInternalServerError:
			return ReceiptRedeemResult{}, ErrPortableState
		default:
			return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxPortableRedeemResponse+1))
	if err != nil || len(raw) == 0 || len(raw) > MaxPortableRedeemResponse {
		return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
	}
	var out ReceiptRedeemResult
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
	}
	if err := validateRedeemResult(out, expectedIDs); err != nil {
		return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
	}
	if len(out.UnitsByKind) != len(expectedUnits) {
		return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
	}
	for kind, units := range expectedUnits {
		if out.UnitsByKind[kind] != units {
			return ReceiptRedeemResult{}, ErrPortableRedeemUnavailable
		}
	}
	return out, nil
}
