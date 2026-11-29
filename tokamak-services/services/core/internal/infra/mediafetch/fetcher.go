package mediafetch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/capture"
)

type Fetcher struct{ client *http.Client }

var errDestinationBlocked = errors.New("remote media destination is not public")

var excludedDestinations = []netip.Prefix{
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicConnection(_ string, address string, _ syscall.RawConn) error {
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil || capture.BlockedAddr(endpoint.Addr()) || !endpoint.Addr().IsGlobalUnicast() {
		return errDestinationBlocked
	}
	for _, prefix := range excludedDestinations {
		if prefix.Contains(endpoint.Addr().Unmap()) {
			return errDestinationBlocked
		}
	}
	return nil
}

func New(timeout time.Duration) *Fetcher {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Fetcher{client: &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, Control: publicConnection}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
			DisableKeepAlives:     true,
		},
	}}
}

func (fetcher *Fetcher) Fetch(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || len(rawURL) > 8192 || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || maxBytes <= 0 {
		return nil, fetchError(ctx, platformerrors.ErrorTypeValidation, "invalid remote media URL or size limit")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, fetchError(ctx, platformerrors.ErrorTypeValidation, "invalid remote media request")
	}
	response, err := fetcher.client.Do(request)
	if err != nil {
		// net/http wraps dial errors in url.Error/net.OpError. Preserve the
		// security refusal's classification before discarding the raw URL/cause.
		if errors.Is(err, errDestinationBlocked) {
			return nil, fetchError(ctx, platformerrors.ErrorTypeValidation, "remote media destination is not public")
		}
		return nil, fetchError(ctx, platformerrors.ErrorTypeExternal, "remote media fetch failed")
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, fetchError(ctx, platformerrors.ErrorTypeValidation, "remote media redirects are not allowed")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fetchError(ctx, platformerrors.ErrorTypeExternal, "remote media returned an unsuccessful status")
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, fetchError(ctx, platformerrors.ErrorTypeExternal, "remote media read failed")
	}
	if int64(len(content)) > maxBytes {
		return nil, fetchError(ctx, platformerrors.ErrorTypeValidation, "remote media exceeds size limit")
	}
	return content, nil
}

func fetchError(ctx context.Context, kind platformerrors.ErrorType, message string) *platformerrors.PlatformError {
	return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, kind, message, nil, "")
}
