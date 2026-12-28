// Package docread asks services for what a program cannot read in a file by itself: the text of
// scanned pages and pictures, and what is said in recordings. The customer names the services, and
// without them nothing leaves this system.
package docread

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/doctext"
	"dcraft/platform/internal/connect/vectors"
)

const (
	atOnce   = 8                // calls to one service
	restTime = 60 * time.Second // after a failure the service is left alone for so long
)

// With gives a source the services in its settings. Without any it returns the source itself.
func With(src connect.Source, s connect.Settings) (connect.Source, error) {
	h, checks, err := helpers(s)
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	if h == nil {
		return src, nil
	}
	return &source{Source: src, help: h, checks: checks}, nil
}

type source struct {
	connect.Source
	help   *doctext.Helpers
	checks []func(context.Context) error
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error {
	return s.Source.Read(doctext.With(ctx, s.help), f)
}

func (s *source) Check(ctx context.Context) error {
	if err := s.Source.Check(ctx); err != nil {
		return err
	}
	for _, check := range s.checks {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func helpers(s connect.Settings) (*doctext.Helpers, []func(context.Context) error, error) {
	h, checks := &doctext.Helpers{}, []func(context.Context) error{}
	if s.Bool("read_pictures", false) {
		p, err := newPictures(s)
		if err != nil {
			return nil, nil, err
		}
		h.Picture, h.PictureBy, h.Pages = p.read, "the service for pictures", min(max(s.Int("pictures_pages", 50), 1), 500)
		h.Mark += "p " + s.Str("pictures_by") + " " + s.Str("pictures_url") + " " + s.Str("pictures_model") + "\n"
		checks = append(checks, p.check)
	}
	if s.Bool("recording_length", false) || s.Bool("write_down_speech", false) {
		h.Recordings = true
		h.Mark += "l\n"
	}
	if s.Bool("write_down_speech", false) {
		l, err := newListener(s)
		if err != nil {
			return nil, nil, err
		}
		h.Listen, h.ListenBy, h.ListenMost = l.listen, "the service for speech", min(max(s.Int("speech_most_mb", 25), 1), 100)<<20
		h.Mark += "s " + s.Str("speech_url") + " " + s.Str("speech_model") + "\n"
		checks = append(checks, l.check)
	}
	if h.Mark == "" {
		return nil, nil, nil
	}
	h.Mark = short(h.Mark)
	return h, checks, nil
}

// service is one address with its key.
type service struct {
	api   *vectors.API
	slots chan struct{}

	mu    sync.Mutex
	until time.Time
	why   error
}

func newService(s connect.Settings, address, name string, head http.Header) (*service, error) {
	tls, err := vectors.TLS("", true)
	if err != nil {
		return nil, err
	}
	api, err := vectors.NewAPI(name, strings.TrimRight(strings.TrimSpace(address), "/"), s.Bool("allow_http", false), head, tls)
	if err != nil {
		return nil, err
	}
	return &service{api: api, slots: make(chan struct{}, atOnce)}, nil
}

// login puts the key where services of the kind of OpenAI expect it.
func login(key, how string) http.Header {
	head := http.Header{}
	if key != "" {
		if how == "api-key" { // Azure
			head.Set("api-key", key)
		} else {
			head.Set("Authorization", "Bearer "+key)
		}
	}
	return head
}

// call runs do unless the service failed just now, and sorts what went wrong: about this one file,
// or about the service.
func (s *service) call(ctx context.Context, do func() error) error {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	why, resting := s.why, time.Now().Before(s.until)
	s.mu.Unlock()
	if resting {
		return why
	}
	err := do()
	switch {
	case err == nil || errors.Is(err, doctext.ErrRefused):
		return err
	case ctx.Err() == nil && aboutTheFile(vectors.Status(err)):
		reason := vectors.Reason(err)
		if reason == "" {
			reason = fmt.Sprintf("answer %d", vectors.Status(err))
		}
		return fmt.Errorf("%w: %s", doctext.ErrRefused, reason)
	case errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("it took too long") // perhaps only this file
	}
	s.mu.Lock()
	s.until, s.why = time.Now().Add(restTime), err
	s.mu.Unlock()
	return err
}

func aboutTheFile(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}
