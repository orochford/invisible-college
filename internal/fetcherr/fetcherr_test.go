package fetcherr

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

// The person reads one plain sentence; the httpx text the Python app showed never comes back.
func TestMessages(t *testing.T) {
	for _, c := range []struct {
		code      int
		noun      string
		scheduled bool
		want      string
	}{
		{410, Feed, true, "The feed no longer exists at this address (the site says it is gone)."},
		{410, Page, false, "The page no longer exists at this address (the site says it is gone)."},
		{404, Feed, true, "Nothing found at this address."},
		{403, Page, true, "The site refuses automated access to this page."},
		{403, Feed, true, "The site refuses automated access to this feed."},
		{401, Page, false, "The site asks for a login, so the app can't read this page."},
		{429, Feed, true, "The site asked for fewer requests. The app will try again later."},
		{429, File, false, "The site asked for fewer requests. Try again later."},
		{500, Feed, true, "The site had a server error. The app will try again later."},
		{503, Page, false, "The site had a server error. Try again later."},
		{400, Page, false, "The site turned down the request (error 400)."},
	} {
		err := Status(c.code, "https://example.test/x", c.noun, c.scheduled)
		if got := err.Error(); got != c.want {
			t.Errorf("%d %s: %q, want %q", c.code, c.noun, got, c.want)
		}
		for _, bad := range []string{"HTTPStatusError", "For more information", "developer.mozilla.org", "Client error"} {
			if strings.Contains(err.Error(), bad) || strings.Contains(err.Detail(), bad) {
				t.Errorf("%d: %q / %q has %q", c.code, err.Error(), err.Detail(), bad)
			}
		}
	}
	err := Status(403, "https://www.war.gov/ufo/", Page, true)
	if d := Detail(err); d != "HTTP 403 Forbidden from https://www.war.gov/ufo/" {
		t.Errorf("detail %q", d)
	}
	if !Blocked(err) || Gone(err) || Code(err) != 403 {
		t.Error("403 is blocked")
	}
	wrapped := errors.Join(errors.New("context"), Status(410, "u", Feed, true))
	if !Gone(wrapped) || Plain(Status(410, "u", Feed, true)) == "" {
		t.Error("410 is gone, also wrapped")
	}
}

func TestNetworkMessages(t *testing.T) {
	ue := func(err error) error { return &url.Error{Op: "Get", URL: "https://x.test/", Err: err} }
	for _, c := range []struct {
		err  error
		want string
	}{
		{ue(&net.DNSError{Err: "no such host", Name: "x.test", IsNotFound: true}), "The app can't find this site. The address may be mistyped, or the site may no longer exist."},
		{ue(context.DeadlineExceeded), "The site took too long to answer."},
		{ue(&net.OpError{Op: "dial", Err: &osSyscall{syscall.ECONNREFUSED}}), "The site refused the connection. It may be down."},
		{ue(errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")), "The site's security certificate isn't valid, so the app didn't connect."},
		{ue(errors.New("something odd")), "The app couldn't connect to the site."},
	} {
		got := Plain(Net("https://x.test/", c.err))
		if got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
		if Detail(Net("https://x.test/", c.err)) == "" {
			t.Errorf("%v: no detail kept", c.err)
		}
	}
	if Plain(errors.New("plain")) != "plain" || Detail(errors.New("plain")) != "" {
		t.Error("other errors pass through")
	}
	var se *StatusError
	if !errors.As(Net("u", Status(http.StatusGone, "u", Feed, true)), &se) {
		t.Error("Net keeps a status error as it is")
	}
}

type osSyscall struct{ errno syscall.Errno }

func (e *osSyscall) Error() string { return e.errno.Error() }
func (e *osSyscall) Unwrap() error { return e.errno }
