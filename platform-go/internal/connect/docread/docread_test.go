package docread

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/doctext"
)

const secret = "canary-key"

// serve is a service written from the documents of its maker.
func serve(t *testing.T, on http.HandlerFunc) string {
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	s := httptest.NewServer(on)
	t.Cleanup(s.Close)
	return s.URL
}

func ready(t *testing.T, s connect.Settings) (*doctext.Helpers, error) {
	t.Helper()
	h, checks, err := helpers(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		if err := check(context.Background()); err != nil {
			if strings.Contains(err.Error(), secret) {
				t.Fatal("the key is in an error")
			}
			return h, err
		}
	}
	return h, nil
}

func read(h *doctext.Helpers, name string, data []byte) doctext.Result {
	ctx := doctext.With(context.Background(), h)
	return doctext.Extract(ctx, doctext.KindFor(ctx, name, ""), data, 10_000)
}

func TestNothingLeavesWithoutASetting(t *testing.T) {
	h, checks, err := helpers(connect.Settings{"pictures_url": "https://x.example", "speech_url": "https://y.example"})
	if h != nil || checks != nil || err != nil {
		t.Fatal("a service is used although nobody switched it on")
	}
	for _, s := range []connect.Settings{
		{"read_pictures": true, "pictures_model": "m"},
		{"read_pictures": true, "pictures_url": "https://x.example"},
		{"read_pictures": true, "pictures_url": "http://x.example", "pictures_model": "m"},
		{"read_pictures": true, "pictures_url": "https://x.example", "pictures_by": azureBy},
		{"write_down_speech": true, "speech_url": "https://x.example"},
		{"write_down_speech": true, "speech_url": "https://x.example", "speech_model": "m", "speech_language": "german"},
	} {
		if _, _, err := helpers(s); err == nil {
			t.Errorf("%v was taken", s)
		}
	}
}

func TestPicturesByChat(t *testing.T) {
	says, reason, status := "Invoice 7", "stop", 200
	var asked atomic.Int32
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		var in struct {
			Model    string
			Messages []struct {
				Role    string
				Content []struct {
					Type  string
					Image struct{ URL string } `json:"image_url"`
				}
			}
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+secret || in.Model != "eye" {
			t.Errorf("a wrong request to %s", r.URL.Path)
		}
		head, body, _ := strings.Cut(in.Messages[0].Content[1].Image.URL, ",")
		raw, _ := base64.StdEncoding.DecodeString(body)
		if _, kind, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil || head != "data:image/"+kind+";base64" {
			t.Errorf("no picture came: %s %v", head, err)
		}
		if status != 200 {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":{"code":"bad_picture","message":"%s and the text of a customer"}}`, secret)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": reason, "message": map[string]any{"content": says}}}})
	})
	h, err := ready(t, connect.Settings{"read_pictures": true, "pictures_url": url + "/v1/", "pictures_key": secret, "pictures_model": "eye", "allow_http": true})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 80, 80)), nil)
	photo := b.Bytes()
	want := func(state, text, note string) {
		t.Helper()
		got := read(h, "a.jpg", photo)
		if got.State != state || got.Text != text || !strings.Contains(got.Note, note) || strings.Contains(got.Note, secret) || strings.Contains(got.Note, "customer") {
			t.Errorf("wanted %s %q %q, got %+v", state, text, note, got)
		}
	}
	want(doctext.Read, "Invoice 7", "can make mistakes")
	says = "```markdown\n| a | b |\n```"
	want(doctext.Read, "| a | b |", "")
	says = "NO_TEXT."
	want(doctext.NoText, "", "no text found in this picture")
	says, reason = "Half of it", "length"
	want(doctext.Partly, "Half of it", "not all of it")
	reason, status = "stop", 400
	want(doctext.NoText, "", "bad_picture")
	if got := read(h, "a.tiff", photo); got.State != doctext.NoText || !strings.Contains(got.Note, "format") {
		t.Errorf("a format that the service does not take: %+v", got)
	}
	status = 401
	want(doctext.ServiceFailed, "", "tried again")
	before := asked.Load()
	want(doctext.ServiceFailed, "", "401") // left alone for a while
	if asked.Load() != before {
		t.Error("a service that failed was asked again at once")
	}
	if _, err := ready(t, connect.Settings{"read_pictures": true, "pictures_url": url + "/v1", "pictures_key": secret, "pictures_model": "eye", "allow_http": true}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a wrong key was not noticed: %v", err)
	}
}

func TestPicturesByAzure(t *testing.T) {
	pollEvery = time.Millisecond
	polls, last := 0, ""
	answer := `{"status":"succeeded","analyzeResult":{"content":"Prices ä\nName Price\nNut 3|5\nEnd","tables":[{"rowCount":2,"columnCount":2,
		"cells":[{"rowIndex":0,"columnIndex":0,"content":"Name"},{"rowIndex":0,"columnIndex":1,"content":"Price"},{"rowIndex":1,"columnIndex":0,"content":"Nut"},{"rowIndex":1,"columnIndex":1,"content":"3|5"}],
		"spans":[{"offset":9,"length":18}]}]}}`
	place := ""
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Ocp-Apim-Subscription-Key") != secret {
			t.Error("the key is missing")
		}
		if r.Method == http.MethodGet {
			if polls++; polls%2 == 1 {
				fmt.Fprint(w, `{"status":"running"}`)
			} else {
				fmt.Fprint(w, answer)
			}
			return
		}
		var in struct{ Base64Source string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		last = in.Base64Source[:4]
		if r.URL.Path != "/documentintelligence/documentModels/prebuilt-layout:analyze" || r.URL.Query().Get("api-version") != "2024-11-30" || r.URL.Query().Get("stringIndexType") != "unicodeCodePoint" {
			t.Errorf("a wrong request: %s", r.URL)
		}
		w.Header().Set("Operation-Location", place+"/documentintelligence/documentModels/prebuilt-layout/analyzeResults/1?api-version=2024-11-30")
		w.WriteHeader(http.StatusAccepted)
	})
	place = url
	s := connect.Settings{"read_pictures": true, "pictures_by": azureBy, "pictures_url": url, "pictures_key": secret, "allow_http": true}
	h, err := ready(t, s)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	_ = gif.Encode(&b, image.NewPaletted(image.Rect(0, 0, 80, 80), palette.Plan9), nil)
	if got := read(h, "a.gif", b.Bytes()); got.State != doctext.Read || got.Text != "Prices ä\n| Name | Price |\n| Nut | 3\\|5 |\n\nEnd" || last != "/9j/" {
		t.Errorf("%+v, sent %s", got, last)
	}
	answer = `{"status":"failed","error":{"code":"InvalidRequest","message":"text of a customer","innererror":{"code":"UnsupportedContent"}}}`
	if got := read(h, "a.png", b.Bytes()); got.State != doctext.NoText || !strings.Contains(got.Note, "UnsupportedContent") || strings.Contains(got.Note, "customer") {
		t.Errorf("%+v", got)
	}
	place = "http://other.example"
	if got := read(h, "a.png", b.Bytes()); got.State != doctext.ServiceFailed || !strings.Contains(got.Note, "where the answer will be") {
		t.Errorf("the key would have gone to another server: %+v", got)
	}
}

func TestAnalysisWithOddTables(t *testing.T) {
	for _, tables := range []string{`{"rowCount":2,"columnCount":2,"spans":[{"offset":-1,"length":5}]}`, `{"rowCount":2,"columnCount":2,"spans":[{"offset":1,"length":9223372036854775807}]}`,
		`{"rowCount":2000000000,"columnCount":2000000000,"spans":[{"offset":0,"length":1}]}`, `{"rowCount":1,"columnCount":1}`, `{"rowCount":-1,"columnCount":-1,"spans":[{"offset":0,"length":1}]}`} {
		var a analysis
		if err := json.Unmarshal([]byte(`{"analyzeResult":{"content":"text","tables":[`+tables+`]}}`), &a); err != nil {
			t.Fatal(err)
		}
		if a.text() != "text" {
			t.Errorf("%s: %q", tables, a.text())
		}
	}
}

func TestSpeech(t *testing.T) {
	answer, form := "", map[string]string{}
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		clear(form)
		if err := r.ParseMultipartForm(1 << 20); err != nil || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("api-key") != secret {
			t.Errorf("a wrong request to %s: %v", r.URL.Path, err)
			return
		}
		for k, v := range r.MultipartForm.Value {
			form[k] = v[0]
		}
		f, head, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		raw, _ := io.ReadAll(f)
		form["name"], form["size"] = head.Filename, fmt.Sprint(len(raw))
		fmt.Fprint(w, answer)
	})
	s := connect.Settings{"write_down_speech": true, "speech_url": url + "/v1", "speech_key": secret, "speech_auth": "api-key", "speech_model": "whisper-1",
		"speech_language": "de", "speech_most_mb": 1, "allow_http": true}
	answer = `{"text":""}`
	h, err := ready(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(h, "a.wav", silence()); got.State != doctext.NoText || got.Note != "a recording, 0:00:01 long, WAV, 0.0 MB. the service for speech heard nobody speak" {
		t.Errorf("%+v", got)
	}
	answer = `{"text":"Hello all. We begin. The end.","duration":"65.4","segments":[{"start":0,"text":" Hello all."},{"start":4.2,"text":" We begin."},{"start":64.6,"text":" The end."}]}`
	got := read(h, "a.opus", []byte("no header that we know"))
	if got.State != doctext.Read || got.Text != "[0:00:00] Hello all. We begin.\n[0:01:05] The end." || !strings.HasPrefix(got.Note, "a recording, 0:01:05 long, OPUS") {
		t.Errorf("%+v", got)
	}
	if form["name"] != "recording.ogg" || form["response_format"] != "verbose_json" || form["timestamp_granularities[]"] != "segment" || form["language"] != "de" || form["size"] != "22" {
		t.Errorf("sent %v", form)
	}
	if got := read(h, "a.mp3", make([]byte, 1<<20+1)); got.State != doctext.TooLarge || !strings.Contains(got.Note, "at most 1 MB") {
		t.Errorf("%+v", got)
	}
	s["speech_times"], s["speech_model"] = false, "gpt-transcribe"
	if h, err = ready(t, s); err != nil {
		t.Fatal(err)
	}
	if got := read(h, "a.mp3", []byte("x")); got.Text != "Hello all. We begin. The end." && len(got.Text) == 0 || form["response_format"] != "json" || form["languages[]"] != "de" || form["timestamp_granularities[]"] != "" {
		t.Errorf("%+v, sent %v", got, form)
	}
	answer = `{"text":"Only words."}`
	if got := read(h, "a.mp3", []byte("x")); got.Text != "Only words." || !strings.Contains(got.Note, "gave no times") {
		t.Errorf("%+v", got)
	}
}

func TestLengthOnly(t *testing.T) {
	h, err := ready(t, connect.Settings{"recording_length": true})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(h, "a.wav", silence()); got.State != doctext.NoText || got.Note != "a recording, 0:00:01 long, WAV, 0.0 MB. What is said in it is not read" {
		t.Errorf("%+v", got)
	}
	if got := read(h, "a.jpg", nil); got.State != doctext.Unsupported {
		t.Errorf("a picture without a service: %+v", got)
	}
}

func TestSlowServiceEnds(t *testing.T) {
	url := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	h, _, err := helpers(connect.Settings{"read_pictures": true, "pictures_url": url, "pictures_model": "m", "allow_http": true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(doctext.With(context.Background(), h), 50*time.Millisecond)
	defer stop()
	if got := doctext.Extract(ctx, "picture:image/png", []byte("x"), 100); got.State != doctext.ServiceFailed || !got.Again {
		t.Errorf("%+v", got)
	}
}
