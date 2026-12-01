// Package fetcherr words the failures of fetching a web page, a feed or a file for the person: one short, plain
// sentence ("The site refuses automated access to this page."), with the technical detail (status code, address,
// the network error) kept apart for a tooltip or the History view. It replaces the httpx-style text the Python
// app showed ("HTTPStatusError: Client error '403 Forbidden' for url '…' For more information check: …").
package fetcherr

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// What a fetch was for: the noun the messages use.
const (
	Page = "page"
	Feed = "feed"
	File = "file"
)

// StatusError is an HTTP error reply (status 400 or more). Its Error is the plain message; Detail is the
// technical line.
type StatusError struct {
	Code int
	URL  string
	Noun string // Page, Feed or File ("" reads as Page)
	// Scheduled: the fetch is a scheduled check that will run again by itself, so the message for a
	// temporary failure (429, 5xx) says the app will try again rather than asking the person to.
	Scheduled bool
}

func (e *StatusError) Error() string  { return Message(e.Code, e.Noun, e.Scheduled) }
func (e *StatusError) Detail() string { return statusDetail(e.Code, e.URL) }

func statusDetail(code int, u string) string {
	s := fmt.Sprintf("HTTP %d", code)
	if t := http.StatusText(code); t != "" {
		s += " " + t
	}
	if u != "" {
		s += " from " + u
	}
	return s
}

// Status makes the error for a reply with status code (400 or more) from u.
func Status(code int, u, noun string, scheduled bool) *StatusError {
	return &StatusError{Code: code, URL: u, Noun: noun, Scheduled: scheduled}
}

// Message is the plain sentence for an HTTP status.
func Message(code int, noun string, scheduled bool) string {
	if noun == "" {
		noun = Page
	}
	later := "Try again later."
	if scheduled {
		later = "The app will try again later."
	}
	switch {
	case code == http.StatusGone:
		return fmt.Sprintf("The %s no longer exists at this address (the site says it is gone).", noun)
	case code == http.StatusNotFound:
		return "Nothing found at this address."
	case code == http.StatusUnauthorized:
		return fmt.Sprintf("The site asks for a login, so the app can't read this %s.", noun)
	case code == http.StatusForbidden:
		return fmt.Sprintf("The site refuses automated access to this %s.", noun)
	case code == http.StatusTooManyRequests:
		return "The site asked for fewer requests. " + later
	case code >= 500:
		return "The site had a server error. " + later
	case code >= 400:
		return fmt.Sprintf("The site turned down the request (error %d).", code)
	}
	return fmt.Sprintf("The site gave an unexpected answer (status %d).", code)
}

// NetError is a request that got no HTTP reply: the address could not be looked up, the connection failed or
// timed out, the certificate was bad. Its Error is the plain message; Detail is Go's error text.
type NetError struct {
	URL string
	Err error
}

func (e *NetError) Error() string  { return netMessage(e.Err) }
func (e *NetError) Detail() string { return e.Err.Error() }
func (e *NetError) Unwrap() error  { return e.Err }

// Net wraps a transport error from fetching u (nil stays nil; an error this package made is returned as it is).
func Net(u string, err error) error {
	if err == nil {
		return nil
	}
	var se *StatusError
	var ne *NetError
	if errors.As(err, &se) || errors.As(err, &ne) {
		return err
	}
	return &NetError{URL: u, Err: err}
}

func netMessage(err error) string {
	var dns *net.DNSError
	var cert x509.UnknownAuthorityError
	var host x509.HostnameError
	var inv x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var ue *url.Error
	switch {
	case errors.As(err, &dns):
		if dns.IsNotFound {
			return "The app can't find this site. The address may be mistyped, or the site may no longer exist."
		}
		if dns.IsTimeout {
			return "Looking up the site's address took too long. Check the internet connection."
		}
		return "The app couldn't look up the site's address. Check the internet connection."
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &ue) && ue.Timeout()):
		return "The site took too long to answer."
	case errors.Is(err, context.Canceled):
		return "The request was cancelled."
	case errors.Is(err, syscall.ECONNREFUSED):
		return "The site refused the connection. It may be down."
	case errors.Is(err, syscall.ECONNRESET):
		return "The site closed the connection before answering."
	case errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH):
		return "The app can't reach the site. Check the internet connection."
	case errors.As(err, &cert) || errors.As(err, &host) || errors.As(err, &inv) || errors.As(err, &rec) ||
		strings.Contains(err.Error(), "x509:") || strings.Contains(err.Error(), "tls:"):
		return "The site's security certificate isn't valid, so the app didn't connect."
	case strings.Contains(err.Error(), "non-public address"):
		return "The app fetches only public web addresses, and this one is a non-public address."
	case strings.Contains(err.Error(), "stopped after") && strings.Contains(err.Error(), "redirects"):
		return "The site keeps redirecting, so the app couldn't reach the page."
	}
	return "The app couldn't connect to the site."
}

// Plain is the plain sentence for any fetch error: this package's own errors as they are, a known transport
// error worded by netMessage, anything else as its text.
func Plain(err error) string {
	if err == nil {
		return ""
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Error()
	}
	var ne *NetError
	if errors.As(err, &ne) {
		return ne.Error()
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return netMessage(err)
	}
	return err.Error()
}

// Detail is the technical text behind Plain ("HTTP 403 Forbidden from https://…", the network error), or ""
// when there is nothing more than the message.
func Detail(err error) string {
	if err == nil {
		return ""
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Detail()
	}
	var ne *NetError
	if errors.As(err, &ne) {
		return ne.Detail()
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return err.Error()
	}
	return ""
}

// Code is the HTTP status of a StatusError (0 for anything else).
func Code(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// Blocked: the site refuses this client (401 or 403). The app does not try to get around it.
func Blocked(err error) bool {
	c := Code(err)
	return c == http.StatusForbidden || c == http.StatusUnauthorized
}

// Gone: nothing is at the address any more (404 or 410).
func Gone(err error) bool { c := Code(err); return c == http.StatusNotFound || c == http.StatusGone }
