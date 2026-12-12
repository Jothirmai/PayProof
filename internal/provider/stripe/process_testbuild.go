//go:build intentguard_process_test

package stripe

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

type localFixtureTransport struct{ destination *url.URL }

func (f localFixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if os.Getenv("INTENTGUARD_TEST_STRIPE_BEFORE_POST") == "1" && request.Method == http.MethodPost &&
		(request.URL.Path == "/v1/payment_intents" || strings.HasSuffix(request.URL.Path, "/confirm") || strings.HasSuffix(request.URL.Path, "/capture")) {
		fmt.Println("barrier:before_stripe_post")
		var signal [1]byte
		if _, err := os.Stdin.Read(signal[:]); err != nil {
			return nil, err
		}
	}
	rewritten := request.Clone(request.Context())
	rewritten.URL.Scheme = f.destination.Scheme
	rewritten.URL.Host = f.destination.Host
	rewritten.Host = f.destination.Host
	rewritten.Header.Del("Authorization")
	return http.DefaultTransport.RoundTrip(rewritten)
}

func (s *SandboxProvider) UseLocalProcessFixture(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return fmt.Errorf("invalid local sandbox test fixture")
	}
	s.client.Transport = localFixtureTransport{destination: u}
	return nil
}
