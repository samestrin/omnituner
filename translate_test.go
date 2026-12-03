package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTranslateConfigCheck(t *testing.T) {
	ok := TranslateConfig{STTURL: "http://stt:8082/v1/", LLMURL: "http://llm:4000", LLMModel: "m", Channels: []TranslateChannel{{Channel: "CA: ICI RDI", From: "fr"}}}
	if err := ok.check(); err != nil {
		t.Fatal(err)
	}
	if ok.STTURL != "http://stt:8082" || ok.To != "en" || ok.delay != defaultTranslateDelay {
		t.Errorf("defaults: %+v", ok)
	}
	for name, bad := range map[string]TranslateConfig{
		"no llm":      {STTURL: "x", Channels: ok.Channels},
		"short delay": {STTURL: "x", LLMURL: "y", LLMModel: "m", Delay: "3s"},
		"no from":     {STTURL: "x", LLMURL: "y", LLMModel: "m", Channels: []TranslateChannel{{Channel: "A"}}},
	} {
		if err := bad.check(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestTranslatedCopies(t *testing.T) {
	numbered := []Channel{
		{ID: "9", Name: "AU (9Now) 9Life", MTA: "700.1"},
		{ID: "4", Name: "CA: ICI RDI", MTA: "706.1", TvgID: "RDI", Sources: []Source{{Sub: "b", ID: "4"}}},
	}
	taken := map[string]bool{"700.1": true, "706.1": true, "706.2": true} // 706.2: a web channel
	tc := &TranslateConfig{To: "en", Channels: []TranslateChannel{{"CA: ICI RDI", "fr", true}, {"Nope", "es", true}}}
	got := translatedCopies(numbered, tc, taken)
	if len(got) != 1 {
		t.Fatalf("got %d copies", len(got))
	}
	c := got[0]
	if c.MTA != "706.3" || c.ID != "4-en" || c.Name != "CA: ICI RDI (English)" || c.From != "fr" || c.TrOf != "706.1" || c.TvgID != "" || len(c.Sources) != 1 {
		t.Errorf("copy = %+v", c)
	}
	if !taken["706.3"] {
		t.Error("the copy's number is not marked taken")
	}
}

// Without "copy", the listed channel itself is translated: no new number.
func TestTranslateInPlace(t *testing.T) {
	numbered := []Channel{
		{ID: "4", Name: "CA: ICI RDI", MTA: "295.1", TvgID: "RDI"},
		{ID: "5", Name: "CA LCN (FL)", MTA: "290.1"},
	}
	taken := map[string]bool{"295.1": true, "290.1": true}
	tc := &TranslateConfig{To: "en", Channels: []TranslateChannel{{Channel: "CA: ICI RDI", From: "fr"}, {Channel: "CA LCN (FL)", From: "fr", Copy: true}}}
	got := translatedCopies(numbered, tc, taken)
	if len(got) != 1 || got[0].ID != "5-en" || got[0].MTA != "290.2" {
		t.Fatalf("copies = %+v, want only LCN's", got)
	}
	rdi := numbered[0]
	if rdi.From != "fr" || rdi.TrOf != "" || rdi.MTA != "295.1" || rdi.Name != "CA: ICI RDI" || rdi.TvgID != "RDI" {
		t.Errorf("in place: %+v", rdi)
	}
	if numbered[1].From != "" {
		t.Errorf("the copied channel itself is translated too: %+v", numbered[1])
	}
}

// A PES split into packets and joined again is unchanged, and the first
// packet keeps its adaptation field (PCR, keyframe flag).
func TestPacketize(t *testing.T) {
	af := []byte{0x50, 1, 2, 3, 4, 5, 6} // RAI + PCR flags, PCR
	for _, n := range []int{20, 176, 177, 183, 184, 400, 5000} {
		pes := make([]byte, n)
		for i := range pes {
			pes[i] = byte(i)
		}
		for _, a := range [][]byte{nil, af} {
			out := packetize(0x100, a, pes)
			if len(out)%tsPacket != 0 {
				t.Fatalf("n=%d: %d bytes", n, len(out))
			}
			var got []byte
			for i := 0; i < len(out); i += tsPacket {
				p := out[i : i+tsPacket]
				if p[0] != tsSync || int(p[1]&0x1f)<<8|int(p[2]) != 0x100 || (p[1]&0x40 != 0) != (i == 0) {
					t.Fatalf("n=%d: bad header %x", n, p[:4])
				}
				if off := payloadAt(p); off > 0 {
					got = append(got, p[off:]...)
				}
			}
			if !bytes.Equal(got, pes) {
				t.Errorf("n=%d af=%v: payload changed", n, a != nil)
			}
			if a != nil && !bytes.Equal(out[5:5+len(af)], af) {
				t.Errorf("n=%d: adaptation field lost", n)
			}
		}
	}
}

type ccEvent struct {
	pts  int64
	kind string
}

// captionEvents feeds 100 groups of pictures (12 s at 25 fps) to pairsFor in decode
// order (I0 P3 B1 B2 P6 B4 B5 ...) and returns what each caption write did.
func captionEvents(tr *translator) []ccEvent {
	var evs []ccEvent
	for g := int64(0); g < 100; g++ {
		for _, k := range []int64{0, 3, 1, 2} {
			pts := (g*3 + k) * 3600
			if k == 0 && g > 0 {
				continue
			}
			pairs := tr.pairsFor(pts)
			if len(pairs) == 0 {
				continue
			}
			kind := "load"
			switch hexPairs(pairs[len(pairs)-1:]) {
			case "942f":
				kind = "show"
			case "942c":
				kind = "clear"
			}
			evs = append(evs, ccEvent{pts, kind})
		}
	}
	return evs
}

func eventKinds(evs []ccEvent) string {
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.kind)
	}
	return strings.Join(kinds, " ")
}

// Pictures come in decode order (B-frames). The load part of a caption must
// be on a picture shown well before the picture with its show part.
func TestPairsForOrder(t *testing.T) {
	tr := &translator{lastShow: unsetTS, shownEnd: unsetTS}
	tr.addCues(90000, 4*90000, "Hello there, this is the news tonight")
	tr.addCues(7*90000, 8*90000, "Second line")
	evs := captionEvents(tr)
	for i, e := range evs {
		if i > 0 && e.pts-evs[i-1].pts <= reorderMargin {
			t.Errorf("%s at %d is too close to %s at %d", e.kind, e.pts, evs[i-1].kind, evs[i-1].pts)
		}
	}
	// The first caption ends at 4 s and the next starts at 7 s, more than
	// captionHold later: the screen is cleared in the gap.
	if got := eventKinds(evs); got != "load show load clear show clear" {
		t.Fatalf("events = %s", got)
	}
	if evs[1].pts < 90000 || evs[3].pts < 4*90000 || evs[4].pts < 7*90000 {
		t.Errorf("a caption shows before its time: %v", evs)
	}
}

// Whisper often ends a line a little early. When the next caption starts
// soon after, the first one stays up until it, so the screen does not go
// blank while the person keeps talking.
func TestCaptionHeldUntilNextClose(t *testing.T) {
	tr := &translator{lastShow: unsetTS, shownEnd: unsetTS}
	tr.addCues(90000, 3*90000, "Hello there, this is the news")
	tr.addCues(4*90000+45000, 6*90000, "Second line")
	evs := captionEvents(tr)
	if got := eventKinds(evs); got != "load show load show clear" {
		t.Fatalf("events = %s, want no clear between the two captions", got)
	}
}

// A short caption with many words stays up for its reading time (17
// characters per second, as in video-subtitles), not just the time Whisper
// gave the line.
func TestCaptionReadingTime(t *testing.T) {
	tr := &translator{lastShow: unsetTS, shownEnd: unsetTS}
	text := "I did not do it, I promise you, and that is the truth" // 53 characters
	tr.addCues(90000, 90000+45000, text)
	if len(tr.cues) != 1 {
		t.Fatalf("%d cues, want 1", len(tr.cues))
	}
	want := int64(90000 + len(text)*90000/readingRate)
	if got := tr.cues[0].end; got != want {
		t.Errorf("end = %d, want %d (reading time)", got, want)
	}
	// A short word keeps the 1.5 s minimum.
	tr2 := &translator{lastShow: unsetTS, shownEnd: unsetTS}
	tr2.addCues(90000, 90000+9000, "Yes")
	if got := tr2.cues[0].end; got != 90000+minCaption {
		t.Errorf("short end = %d, want %d", got, 90000+minCaption)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) Bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.b.Bytes()...)
}

// fakeServers starts a speech server that always hears "Bonjour à tous"
// and an LLM that translates it, and counts their calls.
func fakeServers(t *testing.T) (stt, llm string, calls func() (int, int)) {
	var mu sync.Mutex
	var s, l int
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(8 << 20); err != nil || r.FormValue("language") != "fr" || r.FormValue("response_format") != "verbose_json" {
			http.Error(w, "bad request", 400)
			return
		}
		mu.Lock()
		s++
		mu.Unlock()
		w.Write([]byte(`{"segments":[{"start":0.5,"end":3.5,"text":" Bonjour à tous","no_speech_prob":0.01}]}`))
	}))
	t.Cleanup(sttSrv.Close)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string                     `json:"model"`
			Messages []struct{ Content string } `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Model != "m" || len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Content, "from French to English") {
			http.Error(w, "bad request", 400)
			return
		}
		mu.Lock()
		l++
		mu.Unlock()
		reply, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": `{"translations": [{"id": 1, "text": "Hello everyone"}]}}`}}}}) // the stray "}" is what HY-MT sends
		w.Write(reply)
	}))
	t.Cleanup(llmSrv.Close)
	return sttSrv.URL, llmSrv.URL, func() (int, int) { mu.Lock(); defer mu.Unlock(); return s, l }
}

// runTranslator feeds clip in about real time and returns what the client
// got, and how long until its first bytes.
func runTranslator(t *testing.T, clip []byte, stt, llm string) ([]byte, time.Duration) {
	t.Helper()
	cfg := &TranslateConfig{STTURL: stt, LLMURL: llm, LLMModel: "m", Channels: []TranslateChannel{{Channel: "X", From: "fr"}}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	cfg.delay = 4 * time.Second
	var client syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := newTranslator(ctx, cfg, "fr", "ffmpeg", &client, "test")
	began := time.Now()
	tr.start()
	first := time.Duration(-1)
	seen := func() {
		if first < 0 && len(client.Bytes()) > 0 {
			first = time.Since(began)
		}
	}
	for i := 0; i < len(clip); i += 47 * tsPacket {
		tr.Write(clip[i:min(i+47*tsPacket, len(clip))]) //nolint:errcheck
		time.Sleep(5 * time.Millisecond)
		seen()
	}
	for end := time.Now().Add(cfg.delay + 3*time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		seen()
	}
	cancel()
	tr.close()
	return client.Bytes(), first
}

// The whole path with fake speech and LLM servers: the client gets the
// start picture at once, then the feed with the translated caption in it,
// on one timeline that only moves forward.
func TestTranslatorEndToEnd(t *testing.T) {
	clip := tsClip(t, 10, 12)
	stt, llm, calls := fakeServers(t)
	out, first := runTranslator(t, clip, stt, llm)
	if s, l := calls(); s == 0 || l == 0 {
		t.Fatalf("speech calls %d, LLM calls %d", s, l)
	}
	if first < 0 || first > 3*time.Second {
		t.Errorf("first bytes after %v, want the start picture within 3 s", first)
	}
	pk, _ := probe(t, out)
	checkForward(t, pk)
	if n := countVideo(pk); n < 250 { // 12 s at 25 fps, plus the start picture
		t.Errorf("only %d video packets", n)
	}
	if srt := extractCaptions(t, out); !strings.Contains(srt, "Hello everyone") {
		t.Errorf("captions in the output:\n%s", srt)
	}
}

// When the speech server is down, the video still plays, without captions.
func TestTranslatorServerDown(t *testing.T) {
	clip := tsClip(t, 10, 12)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	out, _ := runTranslator(t, clip, down.URL, down.URL)
	pk, _ := probe(t, out)
	if n := countVideo(pk); n < 250 {
		t.Errorf("only %d video packets", n)
	}
	if srt := withoutStartCaption(extractCaptions(t, out)); srt != "" {
		t.Errorf("unexpected captions:\n%s", srt)
	}
}

// Video that is not H.264 plays through, delayed, without captions.
func TestTranslatorNotH264(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	p := filepath.Join(t.TempDir(), "mpeg2.ts")
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-c:v", "mpeg2video", "-c:a", "mp2", "-f", "mpegts", p)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	clip, _ := os.ReadFile(p)
	stt, llm, _ := fakeServers(t)
	out, _ := runTranslator(t, clip, stt, llm)
	pk, _ := probe(t, out)
	if n := countVideo(pk); n < 250 {
		t.Errorf("only %d video packets", n)
	}
	if srt := withoutStartCaption(extractCaptions(t, out)); srt != "" {
		t.Errorf("unexpected captions:\n%s", srt)
	}
}

// extractCaptions returns the 608 captions in a TS as SRT text.
func extractCaptions(t *testing.T, ts []byte) string {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "out.ts")
	if err := os.WriteFile(in, ts, 0644); err != nil {
		t.Fatal(err)
	}
	srt := filepath.Join(dir, "out.srt")
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "movie="+in+"[out0+subcc]", "-map", "0:s", srt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	b, _ := os.ReadFile(srt)
	return string(b)
}

// A real feed with its own French captions (set OMNITUNER_TEST_CAPTIONED_TS
// to a recording): the output has only the translation.
func TestTranslatorReplacesSourceCaptions(t *testing.T) {
	path := os.Getenv("OMNITUNER_TEST_CAPTIONED_TS")
	if path == "" {
		t.Skip("OMNITUNER_TEST_CAPTIONED_TS not set")
	}
	clip, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(extractCaptions(t, clip)) == "" {
		t.Fatal("the recording has no captions of its own")
	}
	clip = clip[:len(clip)/3/tsPacket*tsPacket] // about 15 s
	stt, llm, _ := fakeServers(t)
	out, _ := runTranslator(t, clip, stt, llm)
	srt := extractCaptions(t, out)
	for _, block := range strings.Split(strings.TrimSpace(srt), "\n\n") {
		lines := strings.Split(block, "\n")
		if len(lines) < 3 {
			continue
		}
		if text := strings.Join(lines[2:], " "); !strings.Contains(text, "Hello everyone") {
			t.Errorf("a caption that is not the translation: %q", text)
		}
	}
	if !strings.Contains(srt, "Hello everyone") {
		t.Errorf("no translation in the output:\n%s", srt)
	}
}

func TestStripCCKeepsOtherSEI(t *testing.T) {
	cc := ccSEI(ccShow([]string{"FR"}))[5:] // payload after the NAL header
	cc = unescape(cc)
	other := []byte{5, 2, 0xaa, 0xbb}                  // user_data_unregistered, 2 bytes
	mixed := append(append([]byte{}, other...), cc...) // other message, then cc, then 0x80
	slice := []byte{0, 0, 1, 0x65, 9, 9}
	au := append(append([]byte{0, 0, 0, 1, 0x06}, emulationPrevent(mixed)...), slice...)
	got, changed := stripCC(au)
	want := append(append([]byte{0, 0, 0, 1, 0x06}, append(append([]byte{}, other...), 0x80)...), slice...)
	if !changed || string(got) != string(want) {
		t.Errorf("mixed SEI:\ngot  %x\nwant %x", got, want)
	}
	only := append(append([]byte{}, ccSEI(ccShow([]string{"FR"}))...), slice...)
	if got, changed := stripCC(only); !changed || string(got) != string(slice) {
		t.Errorf("cc-only SEI: got %x", got)
	}
	if _, changed := stripCC(slice); changed {
		t.Error("no SEI: changed")
	}
}

// A malformed reply is asked again once; a server error is not.
func TestTranslateRetriesBadReply(t *testing.T) {
	replies := []string{
		`{"translations": [{"id": 1, "- Hello"}]}`, // no "text" key, as Hy-MT3 once sent
		`{"translations": [{"id": 1, "text": "Hello"}]}`,
	}
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := replies[min(calls, len(replies)-1)]
		calls++
		mu.Unlock()
		reply, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": c}}}})
		w.Write(reply)
	}))
	defer srv.Close()
	cfg := &TranslateConfig{STTURL: srv.URL, LLMURL: srv.URL, LLMModel: "m", Channels: []TranslateChannel{{Channel: "X", From: "fr"}}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	tr := newTranslator(context.Background(), cfg, "fr", "ffmpeg", &bytes.Buffer{}, "test")
	defer tr.close()
	out, err := tr.translate([]string{"Bonjour"})
	if err != nil || len(out) != 1 || out[0] != "Hello" || calls != 2 {
		t.Fatalf("got %q, %v after %d calls; want Hello after 2", out, err, calls)
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		http.Error(w, "busy", 503)
	}))
	defer down.Close()
	cfg.LLMURL, calls = down.URL, 0
	if _, err := tr.translate([]string{"Bonjour"}); err == nil || calls != 1 {
		t.Fatalf("server error: %v after %d calls; want an error after 1", err, calls)
	}
}

// The start picture carries a caption, so Plex sees a caption track from the
// first second (it decides at tune-in whether a channel has captions).
func TestStartPictureHasCaptions(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	var buf bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runFFmpeg(ctx, bin, "test", &slateCaptioner{w: &buf}, slateArgs(translatingImage(), 4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := extractCaptions(t, buf.Bytes()); !strings.Contains(got, "Translation Starting") {
		t.Errorf("captions in the start picture: %q", got)
	}
}

// withoutStartCaption drops the start picture's "Translation Starting..."
// cues from an SRT and returns the rest of the caption text.
func withoutStartCaption(srt string) string {
	var keep []string
	for _, block := range strings.Split(strings.ReplaceAll(srt, "\r", ""), "\n\n") {
		lines := strings.Split(strings.TrimSpace(block), "\n")
		if len(lines) < 3 || strings.Contains(block, "Translation Starting") {
			continue
		}
		keep = append(keep, strings.Join(lines[2:], " "))
	}
	return strings.Join(keep, "\n")
}

// When the feed starts, the start picture's caption is erased on the first
// picture, even when no translation is due yet.
func TestStartCaptionClearedWhenFeedStarts(t *testing.T) {
	cfg := &TranslateConfig{STTURL: "http://x", LLMURL: "http://x", LLMModel: "m", Channels: []TranslateChannel{{Channel: "X", From: "fr"}}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	tr := newTranslator(context.Background(), cfg, "fr", "ffmpeg", &bytes.Buffer{}, "test")
	defer tr.close()
	tr.feedStarted()
	if got := hexPairs(tr.captionPairs(90000)); got != hexPairs(ccClear()) {
		t.Errorf("first picture: %s, want the clear", got)
	}
	if got := tr.captionPairs(93000); len(got) != 0 {
		t.Errorf("second picture: %s, want nothing", hexPairs(got))
	}
}

// Live sources often arrive in bursts with pauses of several seconds (HLS
// segments). A pause like that must not bring back the start picture.
func TestTranslatorBurstsKeepTheFeed(t *testing.T) {
	clip := tsClip(t, 10, 12)
	cfg := &TranslateConfig{STTURL: "http://127.0.0.1:1", LLMURL: "http://127.0.0.1:1", LLMModel: "m", Channels: []TranslateChannel{{Channel: "X", From: "fr"}}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	cfg.delay = 4 * time.Second
	var logs syncBuf
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	var client syncBuf
	tr := newTranslator(context.Background(), cfg, "fr", "ffmpeg", &client, "test")
	tr.start()
	half := len(clip) / 2 / tsPacket * tsPacket
	tr.Write(clip[:half])       //nolint:errcheck
	time.Sleep(5 * time.Second) // a 5 s pause in the source, as seen on ICI RDI
	tr.Write(clip[half:])       //nolint:errcheck
	time.Sleep(cfg.delay + 2*time.Second)
	tr.close()
	if n := strings.Count(string(logs.Bytes()), "(translated): new feed"); n != 1 {
		t.Errorf("the feed started %d times, want 1:\n%s", n, logs.Bytes())
	}
}
