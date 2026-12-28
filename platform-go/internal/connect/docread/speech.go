package docread

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"path"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/doctext"
	"dcraft/platform/internal/connect/vectors"
)

type listener struct {
	*service
	model, language string
	times           bool
}

func newListener(s connect.Settings) (*listener, error) {
	l := &listener{model: strings.TrimSpace(s.Str("speech_model")), language: strings.ToLower(strings.TrimSpace(s.Str("speech_language"))), times: s.Bool("speech_times", true)}
	if err := s.Need("speech_url"); err != nil {
		return nil, err
	}
	if l.model == "" {
		return nil, connect.Fatal(errors.New("name the model that writes down speech"))
	}
	if n := len(l.language); n != 0 && n != 2 {
		return nil, connect.Fatal(errors.New("the language of the recordings must be two letters, such as de"))
	}
	var err error
	l.service, err = newService(s, s.Str("speech_url"), "the service for speech", login(s.Str("speech_key"), s.Str("speech_auth")))
	return l, err
}

// The names under which services know some containers.
var sameAs = map[string]string{".mov": ".mp4", ".m4v": ".mp4", ".opus": ".ogg", ".oga": ".ogg"}

// ask sends a recording in the format of OpenAI, which many servers speak.
// https://developers.openai.com/api/reference/resources/audio/subresources/transcriptions
// https://docs.vllm.ai/en/latest/serving/openai_compatible_server.html#transcriptions-api
func (l *listener) ask(ctx context.Context, name string, data []byte) (out doctext.Transcript, err error) {
	if ending := strings.ToLower(path.Ext(name)); sameAs[ending] != "" {
		name = strings.TrimSuffix(name, path.Ext(name)) + sameAs[ending]
	}
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	set := func(key, value string) { _ = form.WriteField(key, value) } // a Buffer does not fail
	set("model", l.model)
	if l.times {
		set("response_format", "verbose_json")
		set("timestamp_granularities[]", "segment")
	} else {
		set("response_format", "json")
	}
	if l.language != "" && strings.HasPrefix(l.model, "gpt-transcribe") {
		set("languages[]", l.language)
	} else if l.language != "" {
		set("language", l.language)
	}
	file, err := form.CreateFormFile("file", name)
	if err != nil {
		return out, err
	}
	_, _ = file.Write(data)
	_ = form.Close()
	var said struct {
		Text     string `json:"text"`
		Duration any    `json:"duration"` // some servers write it as text
		Segments []struct {
			Start float64 `json:"start"`
			Text  string  `json:"text"`
		} `json:"segments"`
	}
	if _, err = l.api.Do(ctx, http.MethodPost, "audio/transcriptions", nil, vectors.Raw{Kind: form.FormDataContentType(), Body: b.Bytes()}, &said); err != nil {
		return out, err
	}
	out.Text = said.Text
	switch d := said.Duration.(type) {
	case float64:
		out.Seconds = d
	case string:
		_, _ = fmt.Sscan(d, &out.Seconds)
	}
	for _, s := range said.Segments {
		out.Lines = append(out.Lines, doctext.Line{From: s.Start, Text: s.Text})
	}
	return out, nil
}

func (l *listener) listen(ctx context.Context, name string, data []byte) (out doctext.Transcript, err error) {
	err = l.call(ctx, func() (err error) {
		out, err = l.ask(ctx, name, data)
		return err
	})
	return out, err
}

// silence is one second of it, as a WAV file.
func silence() []byte {
	const rate = 16000
	var b bytes.Buffer
	put := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	put(uint32(36 + 2*rate))
	b.WriteString("WAVEfmt ")
	put(uint32(16))
	put([]uint16{1, 1})
	put([]uint32{rate, 2 * rate})
	put([]uint16{2, 16})
	b.WriteString("data")
	put(uint32(2 * rate))
	b.Write(make([]byte, 2*rate))
	return b.Bytes()
}

func (l *listener) check(ctx context.Context) error {
	if _, err := l.ask(ctx, "test.wav", silence()); err != nil { // nothing of the customer was sent
		return connect.Fatal(fmt.Errorf("writing down speech does not work: %w", vectors.Explain(err)))
	}
	return nil
}
