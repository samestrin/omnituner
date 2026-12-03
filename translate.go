package main

// Live translated captions. A channel listed under "translate" gets a
// second channel in the lineup (for example 706.2 "CA: ICI RDI (English)").
// It plays the same feed a little behind live, with captions in the
// target language:
//
//   - the sound goes to a small ffmpeg that turns it into 16 kHz mono PCM;
//   - every ~5 s of sound goes to a speech-to-text server (Whisper,
//     OpenAI-style API), which returns the words with their times;
//   - a chat LLM (OpenAI-style API) translates the words;
//   - the feed waits in a delay buffer, and each translated line goes into
//     the video as CEA-608 captions (cc608.go) at the time it was said.
//
// While the buffer fills (and if it ever runs empty), the client gets a
// "Translation Starting" picture, so Plex starts playing at once. The
// translation can never stop the video: when a server is slow or down,
// that part has no captions.

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// TranslateConfig is the "translate" block of config.json.
type TranslateConfig struct {
	STTURL   string             `json:"stt_url"`   // OpenAI-style speech-to-text server (Whisper)
	STTModel string             `json:"stt_model"` // model name sent to it
	LLMURL   string             `json:"llm_url"`   // OpenAI-style chat server
	LLMModel string             `json:"llm_model"`
	To       string             `json:"to"`    // target language code, default "en"
	Delay    string             `json:"delay"` // how far behind live, default "15s"
	Channels []TranslateChannel `json:"channels"`

	delay          time.Duration
	sttKey, llmKey string
}

// TranslateChannel names a lineup channel and the language it speaks. The
// channel itself gets the captions, unless Copy asks for a separate
// translated copy on the next minor number (the original stays live).
type TranslateChannel struct {
	Channel string `json:"channel"`
	From    string `json:"from"`
	Copy    bool   `json:"copy,omitempty"`
}

const (
	defaultTranslateDelay = 15 * time.Second
	sttRate               = 16000                    // samples per second sent to speech-to-text
	chunkMin, chunkMax    = 4 * sttRate, 6 * sttRate // a chunk is cut at the quietest point in between
	silentRMS             = 120.0                    // a chunk this quiet is not sent
	reorderMargin         = 36000                    // 0.4 s in 90 kHz ticks: more than any B-frame reordering
	maxDelayBytes         = 96 << 20                 // delay buffer limit per session
	minCaption            = 135000                   // 1.5 s: shortest time a caption shows
	readingRate           = 17                       // characters per second a viewer reads (same as video-subtitles)
	captionHold           = 180000                   // 2 s: a caption stays up until the next one if it starts this soon
)

// check fills defaults and reports a config error.
func (t *TranslateConfig) check() error {
	if t.STTURL == "" || t.LLMURL == "" || t.LLMModel == "" {
		return errors.New("translate: stt_url, llm_url and llm_model are needed")
	}
	t.STTURL, t.LLMURL = apiBase(t.STTURL), apiBase(t.LLMURL)
	if t.STTModel == "" {
		t.STTModel = "whisper-1"
	}
	if t.To == "" {
		t.To = "en"
	}
	t.delay = defaultTranslateDelay
	if t.Delay != "" {
		d, err := time.ParseDuration(t.Delay)
		if err != nil || d < 8*time.Second || d > time.Minute {
			return fmt.Errorf("translate: delay %q must be between 8s and 1m", t.Delay)
		}
		t.delay = d
	}
	for _, c := range t.Channels {
		if c.Channel == "" || c.From == "" {
			return errors.New(`translate: each channel needs "channel" and "from"`)
		}
	}
	t.sttKey, t.llmKey = os.Getenv("OMNITUNER_STT_KEY"), os.Getenv("OMNITUNER_LLM_KEY")
	return nil
}

// apiBase turns "http://host:4000/v1/" into "http://host:4000".
func apiBase(u string) string {
	return strings.TrimSuffix(strings.TrimRight(u, "/"), "/v1")
}

var langNames = map[string]string{
	"en": "English", "fr": "French", "es": "Spanish", "it": "Italian", "de": "German",
	"pt": "Portuguese", "nl": "Dutch", "pl": "Polish", "ru": "Russian", "uk": "Ukrainian",
	"ar": "Arabic", "zh": "Chinese", "ja": "Japanese", "ko": "Korean", "hi": "Hindi",
	"tr": "Turkish", "el": "Greek", "he": "Hebrew", "vi": "Vietnamese", "tl": "Tagalog",
}

func langName(code string) string {
	if n, ok := langNames[strings.ToLower(code)]; ok {
		return n
	}
	return code
}

// translatedCopies sets up translation for each channel named in tc. A
// channel translated in place (the default) is marked in numbered. With
// "copy", it returns a copy numbered on the same major with the first free
// minor (706.1 -> 706.2), and marks numbers it uses in taken.
func translatedCopies(numbered []Channel, tc *TranslateConfig, taken map[string]bool) []Channel {
	var out []Channel
	for _, want := range tc.Channels {
		var main *Channel
		for i := range numbered {
			c := &numbered[i]
			if c.From == "" && (c.Name == want.Channel || dedupeKey(c.Name) != "" && dedupeKey(c.Name) == dedupeKey(want.Channel)) {
				main = c
				break
			}
		}
		if main == nil {
			log.Printf("translate: no channel %q in the lineup (skipped)", want.Channel)
			continue
		}
		if !want.Copy {
			main.From = want.From
			continue
		}
		major := strings.SplitN(main.MTA, ".", 2)[0]
		num := ""
		for m := 2; m < 100 && num == ""; m++ {
			if n := fmt.Sprintf("%s.%d", major, m); !taken[n] {
				num = n
			}
		}
		if num == "" {
			continue
		}
		taken[num] = true
		c := *main
		c.ID = main.ID + "-" + tc.To
		c.Name = main.Name + " (" + langName(tc.To) + ")"
		c.TvgID = ""
		c.MTA = num
		c.From, c.TrOf = want.From, main.MTA
		c.Sources = append([]Source(nil), main.Sources...)
		out = append(out, c)
	}
	return out
}

//go:embed assets/translating.jpg
var translatingJPG []byte

var (
	translatingOnce sync.Once
	translatingPath string
)

func translatingImage() string {
	translatingOnce.Do(func() { translatingPath = writeImage("omnituner-translating.jpg", translatingJPG) })
	return translatingPath
}

// trShim is the ResponseWriter streamRemux writes to for a translated
// channel: headers go to the client, the stream goes to the translator.
type trShim struct {
	client http.ResponseWriter
	t      *translator
	direct bool // the request was refused: the error text goes to the client
}

func (s *trShim) Header() http.Header { return s.client.Header() }

func (s *trShim) WriteHeader(code int) {
	s.client.WriteHeader(code)
	if code == http.StatusOK {
		s.t.start()
	} else {
		s.direct = true
	}
}

func (s *trShim) Write(p []byte) (int, error) {
	if s.direct {
		return s.client.Write(p)
	}
	return s.t.Write(p)
}

// tsUnit is a piece of the stream in the delay buffer: a whole video PES
// (one picture), or one or more other packets.
type tsUnit struct {
	at    time.Time
	data  []byte
	video bool
	pts   int64
}

// cue is a translated caption, timed on the stream's own clock.
type cue struct {
	start, end int64
	rows       []string
	loaded     bool
	loadPTS    int64
}

type translator struct {
	cfg    *TranslateConfig
	from   string
	ffmpeg string
	tag    string
	out    *splicer // client side: the start picture and the delayed feed
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	done   chan struct{}
	http   *http.Client

	mu        sync.Mutex
	part      []byte
	units     []tsUnit
	size      int
	pmtPID    int
	videoPID  int
	videoType byte
	audioPID  int
	vbuf      []byte
	vat       time.Time
	vpts      int64
	tap       chan []byte
	tapReady  bool  // the tap ffmpeg has the stream tables
	tapFirst  int64 // PTS of the first audio sent to the tap ffmpeg
	noH264    bool
	fmtW      int // the source's picture size, from its SPS
	fmtH      int
	fmtPTS    []int64 // the first picture times, for the frame rate

	cmu      sync.Mutex
	cues     []*cue
	history  []ctxLine
	lastShow int64
	shownEnd int64

	logMu    sync.Mutex
	loggedAt map[string]time.Time

	clearStart bool // erase the start picture's caption on the next picture
}

type ctxLine struct {
	Source      string `json:"source"`
	Translation string `json:"translation"`
}

func newTranslator(ctx context.Context, cfg *TranslateConfig, from, ffmpeg string, client io.Writer, tag string) *translator {
	ctx, cancel := context.WithCancel(ctx)
	return &translator{
		cfg: cfg, from: from, ffmpeg: ffmpeg, tag: tag,
		out: newSplicer(client, tag+" (translated)"),
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		// The speech and LLM servers are local; never send them through the VPN proxy.
		http:     &http.Client{Transport: &http.Transport{Proxy: nil}},
		tap:      make(chan []byte, 2048),
		tapFirst: unsetTS, lastShow: unsetTS, shownEnd: unsetTS,
		loggedAt: map[string]time.Time{},
	}
}

// start begins playing to the client; called once the response is 200.
func (t *translator) start() {
	t.once.Do(func() {
		go t.output()
		go t.tapLoop()
	})
}

// close stops the session's goroutines and ffmpegs.
func (t *translator) close() {
	t.cancel()
	t.once.Do(func() { close(t.done) }) // never started: nothing to wait for
	select {
	case <-t.done:
	case <-time.After(5 * time.Second): // a write to a dead client can hang a while
	}
}

// logOnce logs msg at most once a minute per key.
func (t *translator) logOnce(key, msg string) {
	t.logMu.Lock()
	defer t.logMu.Unlock()
	if time.Since(t.loggedAt[key]) < time.Minute {
		return
	}
	t.loggedAt[key] = time.Now()
	log.Printf("%s: translation: %s", t.tag, msg)
}

// Write takes the live stream (from the input splicer) into the delay buffer.
func (t *translator) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.part = append(t.part, p...)
	now := time.Now()
	i := 0
	for len(t.part)-i >= tsPacket {
		if t.part[i] != tsSync {
			i++
			continue
		}
		pkt := make([]byte, tsPacket)
		copy(pkt, t.part[i:i+tsPacket])
		i += tsPacket
		t.packet(pkt, now)
	}
	t.part = append(t.part[:0], t.part[i:]...)
	for t.size > maxDelayBytes && len(t.units) > 0 { // the client stopped reading
		t.size -= len(t.units[0].data)
		t.units = t.units[1:]
	}
	return len(p), nil
}

// payloadAt returns where pkt's payload starts, or -1 when it has none.
func payloadAt(pkt []byte) int {
	afc := pkt[3] >> 4 & 3
	off := 4
	if afc&2 != 0 {
		off = 5 + int(pkt[4])
	}
	if afc&1 == 0 || off >= tsPacket {
		return -1
	}
	return off
}

func (t *translator) packet(pkt []byte, now time.Time) {
	pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
	pusi := pkt[1]&0x40 != 0
	off := payloadAt(pkt)
	switch {
	case pid == 0:
		if pusi && off > 0 {
			if p := parsePAT(pkt[off:]); p > 0 {
				t.pmtPID = p
			}
		}
		t.toTap(pkt)
	case pid == t.pmtPID && t.pmtPID != 0:
		if pusi && off > 0 {
			if v, vt, a, ok := parsePMT(pkt[off:]); ok {
				t.videoPID, t.videoType, t.audioPID = v, vt, a
				if vt != 0x1b && !t.noH264 {
					t.noH264 = true
					t.logOnce("h264", "the video is not H.264, so it plays without captions")
				}
			}
		}
		t.toTap(pkt)
		t.tapReady = true
	case pid == t.audioPID && t.audioPID != 0:
		if t.tapFirst == unsetTS && t.tapReady && pusi && off > 0 {
			t.tapFirst = pesPTS(pkt[off:])
		}
		if t.tapFirst != unsetTS {
			t.toTap(pkt)
		}
	case pid == t.videoPID && t.videoType == 0x1b:
		if pusi {
			t.flushVideo()
			t.vat, t.vpts = now, unsetTS
			if off > 0 {
				t.vpts = pesPTS(pkt[off:])
			}
			t.vbuf = append([]byte(nil), pkt...)
			return
		}
		if t.vbuf != nil {
			t.vbuf = append(t.vbuf, pkt...)
			return
		}
	}
	t.add(tsUnit{at: now, data: pkt})
}

func (t *translator) flushVideo() {
	if t.vbuf != nil {
		t.learnFormat(t.vbuf, t.vpts)
		t.add(tsUnit{at: t.vat, data: t.vbuf, video: true, pts: t.vpts})
		t.vbuf = nil
	}
}

func (t *translator) add(u tsUnit) {
	t.size += len(u.data)
	if n := len(t.units); n > 0 && !u.video && !t.units[n-1].video && u.at.Sub(t.units[n-1].at) < 20*time.Millisecond {
		t.units[n-1].data = append(t.units[n-1].data, u.data...)
		return
	}
	t.units = append(t.units, u)
}

func (t *translator) toTap(pkt []byte) {
	select {
	case t.tap <- pkt:
	default:
		t.logOnce("tap", "the sound reader fell behind; some sound was skipped")
	}
}

// ready removes and returns the units that have waited the full delay.
func (t *translator) ready(now time.Time) []tsUnit {
	t.mu.Lock()
	defer t.mu.Unlock()
	cut := now.Add(-t.cfg.delay)
	n := 0
	for n < len(t.units) && !t.units[n].at.After(cut) {
		n++
	}
	if n == 0 {
		return nil
	}
	out := t.units[:n:n]
	t.units = t.units[n:]
	for _, u := range out {
		t.size -= len(u.data)
	}
	return out
}

func (t *translator) hasReady(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.units) > 0 && !t.units[0].at.After(now.Add(-t.cfg.delay))
}

// formatWait is how long the start picture waits for the source's size and
// frame rate; after that it uses 1080p at 30 frames per second.
const formatWait = 2 * time.Second

// feedGap is how long the delayed feed can send nothing before the start
// picture shows again. Live sources often arrive in bursts with pauses of
// 4 to 6 seconds (HLS segments); only a longer pause is an outage.
const feedGap = 10 * time.Second

// output plays the start picture until the buffer holds a full delay, then
// the delayed feed with captions; back to the picture if the buffer runs dry.
func (t *translator) output() {
	defer close(t.done)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	live, idle := false, time.Now()
	for t.ctx.Err() == nil {
		if !live {
			t.playStartPicture()
			if t.ctx.Err() != nil {
				return
			}
			t.out.newRun("translated")
			t.feedStarted()
			live, idle = true, time.Now()
		}
		select {
		case <-t.ctx.Done():
			return
		case now := <-tick.C:
			units := t.ready(now)
			if len(units) == 0 {
				if now.Sub(idle) > feedGap {
					live = false
				}
				continue
			}
			idle = now
			for _, u := range units {
				data := u.data
				if u.video {
					data = t.withCaptions(u)
				}
				if _, err := t.out.Write(data); err != nil {
					t.cancel() // the client is gone
					return
				}
			}
		}
	}
}

// playStartPicture plays the "Translation Starting" picture until the
// delayed feed is ready.
func (t *translator) playStartPicture() {
	if t.hasReady(time.Now()) {
		return
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	// Wait a moment for the source's size and frame rate, so the picture
	// matches the feed that follows it.
	f, ok := t.videoFormat()
	for wait := time.Now().Add(formatWait); !ok && time.Now().Before(wait) && t.ctx.Err() == nil; f, ok = t.videoFormat() {
		<-tick.C
	}
	if !ok {
		f = defaultFormat
	}
	log.Printf("%s: start picture at %s (source format known: %v)", t.tag, f, ok)
	for t.ctx.Err() == nil {
		t.out.newRun(slateKey)
		ctx, stop := context.WithCancel(t.ctx)
		ended := make(chan error, 1)
		began := time.Now()
		go func() {
			ended <- runFFmpeg(ctx, t.ffmpeg, t.tag, &slateCaptioner{w: t.out}, slateArgsFor(translatingImage(), 10*time.Minute, f))
		}()
	wait:
		for {
			select {
			case <-t.ctx.Done():
				stop()
				<-ended
				return
			case err := <-ended:
				stop()
				if time.Since(began) < 5*time.Second { // ffmpeg cannot play it: wait without a picture
					t.logOnce("slate", fmt.Sprintf("start picture failed (%v)", err))
					for t.ctx.Err() == nil && !t.hasReady(time.Now()) {
						<-tick.C
					}
					return
				}
				break wait
			case now := <-tick.C:
				if t.hasReady(now) {
					stop()
					<-ended
					return
				}
			}
		}
	}
}

// slateCaptioner adds a "Translation Starting" caption to the start
// picture. Plex decides when a channel starts whether it has captions; without
// caption data in the first seconds it offers no captions for the session.
type slateCaptioner struct {
	w        io.Writer
	part     []byte
	pmtPID   int
	videoPID int
	vbuf     []byte
	n        int // pictures sent
}

func (s *slateCaptioner) Write(p []byte) (int, error) {
	s.part = append(s.part, p...)
	var out []byte
	i := 0
	for len(s.part)-i >= tsPacket {
		if s.part[i] != tsSync {
			i++
			continue
		}
		pkt := s.part[i : i+tsPacket : i+tsPacket]
		i += tsPacket
		pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
		pusi := pkt[1]&0x40 != 0
		off := payloadAt(pkt)
		switch {
		case pid == 0 && pusi && off > 0:
			if v := parsePAT(pkt[off:]); v > 0 {
				s.pmtPID = v
			}
		case pid == s.pmtPID && s.pmtPID != 0 && pusi && off > 0:
			if v, vt, _, ok := parsePMT(pkt[off:]); ok && vt == 0x1b {
				s.videoPID = v
			}
		case pid == s.videoPID && s.videoPID != 0:
			if pusi {
				out = append(out, s.flush()...)
			}
			s.vbuf = append(s.vbuf, pkt...)
			continue
		}
		out = append(out, pkt...)
	}
	s.part = append(s.part[:0], s.part[i:]...)
	if len(out) > 0 {
		if _, err := s.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// flush returns the buffered picture with its caption bytes: the caption
// is loaded and shown again every 2 seconds (60 pictures), the two parts
// 1 second apart so reordered pictures cannot swap them.
func (s *slateCaptioner) flush() []byte {
	if s.vbuf == nil {
		return nil
	}
	rows := []string{"Translation Starting..."}
	var pairs [][2]byte
	switch s.n % 60 {
	case 0:
		pairs = ccLoad(rows)
	case 30:
		pairs = ccShow(rows)
	default:
		pairs = [][2]byte{ccNullPr}
	}
	s.n++
	out := addCaption(s.vbuf, pairs)
	s.vbuf = nil
	return out
}

// withCaptions adds the caption bytes due on this picture, if any.
func (t *translator) withCaptions(u tsUnit) []byte {
	if u.pts == unsetTS {
		return u.data
	}
	return addCaption(u.data, t.captionPairs(u.pts))
}

// feedStarted marks that the start picture's caption must be erased.
// Only the output goroutine calls it and captionPairs.
func (t *translator) feedStarted() { t.clearStart = true }

// captionPairs is pairsFor plus, on the first picture after the start
// picture, the erase of its "Translation Starting" caption.
func (t *translator) captionPairs(pts int64) [][2]byte {
	pairs := t.pairsFor(pts)
	if t.clearStart && len(pairs)+2 <= ccMaxPair {
		pairs = append(ccClear(), pairs...)
		t.clearStart = false
	}
	return pairs
}

// pairsFor returns the 608 pairs for the picture shown at pts. Pictures
// come in decode order, so parts that must be seen in order go on pictures
// at least reorderMargin apart.
func (t *translator) pairsFor(pts int64) [][2]byte {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	for len(t.cues) > 0 && ptsDiff(pts, t.cues[0].end) > 0 { // too late to show
		t.cues = t.cues[1:]
	}
	if t.shownEnd != unsetTS && ptsDiff(pts, t.shownEnd) >= 0 && ptsDiff(pts, t.lastShow) > reorderMargin {
		if len(t.cues) == 0 || ptsDiff(t.cues[0].start, t.shownEnd) > captionHold {
			t.shownEnd = unsetTS
			return ccClear()
		}
	}
	if len(t.cues) == 0 {
		return nil
	}
	c := t.cues[0]
	switch {
	case !c.loaded:
		if t.lastShow != unsetTS && ptsDiff(pts, t.lastShow) <= reorderMargin {
			return nil
		}
		c.loaded, c.loadPTS = true, pts
		return ccLoad(c.rows)
	case ptsDiff(pts, c.start) >= 0 && ptsDiff(pts, c.loadPTS) > reorderMargin:
		t.cues = t.cues[1:]
		t.lastShow, t.shownEnd = pts, c.end
		return ccShow(c.rows)
	}
	return nil
}

// addCues adds a translated line said from start to end (stream clock),
// split into captions of at most ccRows rows, each shown for a time in
// proportion to its length.
func (t *translator) addCues(start, end int64, text string) {
	rows := ccWrap(ccSafe(text))
	if len(rows) == 0 {
		return
	}
	var parts [][]string
	total := 0
	for i := 0; i < len(rows); i += ccRows {
		p := rows[i:min(i+ccRows, len(rows))]
		parts = append(parts, p)
		total += len(strings.Join(p, " "))
	}
	span := ptsDiff(end, start)
	t.cmu.Lock()
	defer t.cmu.Unlock()
	at := start
	for i, p := range parts {
		stop := end
		if i < len(parts)-1 {
			stop = ptsAdd(at, span*int64(len(strings.Join(p, " ")))/int64(total))
		}
		if read := max(minCaption, int64(len(strings.Join(p, " "))*90000/readingRate)); ptsDiff(stop, at) < read {
			stop = ptsAdd(at, read)
		}
		if n := len(t.cues); n > 0 && ptsDiff(at, t.cues[n-1].start) <= 0 {
			continue // out of order
		}
		if n := len(t.cues); n > 0 && ptsDiff(t.cues[n-1].end, at) > 0 {
			t.cues[n-1].end = at // the next caption replaces it
		}
		t.cues = append(t.cues, &cue{start: at, end: stop, rows: p})
		at = stop
	}
}

// tapLoop runs the sound ffmpeg and restarts it if it stops.
func (t *translator) tapLoop() {
	for t.ctx.Err() == nil {
		err := t.runTap()
		if t.ctx.Err() != nil {
			return
		}
		t.logOnce("tapexit", fmt.Sprintf("sound reader stopped (%v), restarting", err))
		select {
		case <-t.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (t *translator) runTap() error {
	t.mu.Lock()
	t.tapReady, t.tapFirst = false, unsetTS
	for len(t.tap) > 0 {
		<-t.tap
	}
	t.mu.Unlock()
	cmd := exec.CommandContext(t.ctx, t.ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "mpegts", "-analyzeduration", "2000000", "-i", "pipe:0",
		"-map", "0:a:0", "-vn", "-af", fmt.Sprintf("aresample=%d:async=1", sttRate), "-ac", "1",
		"-f", "s16le", "pipe:1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return err
	}
	go logFFmpeg(t.tag+" (sound reader)", stderr)
	go func() {
		defer stdin.Close()
		for {
			select {
			case <-t.ctx.Done():
				return
			case pkt := <-t.tap:
				if _, err := stdin.Write(pkt); err != nil {
					return
				}
			}
		}
	}()
	chunks := make(chan sttChunk, 2)
	go t.translateLoop(chunks)
	t.readPCM(stdout, chunks)
	close(chunks)
	return cmd.Wait()
}

type sttChunk struct {
	pts int64 // stream time of the first sample
	pcm []int16
}

// readPCM cuts the sound into chunks at quiet points and queues them,
// dropping the oldest when the servers fall behind.
func (t *translator) readPCM(r io.Reader, chunks chan sttChunk) {
	var pcm []int16
	var pos int64 // samples before pcm[0]
	buf := make([]byte, 32000)
	for {
		n, err := io.ReadFull(r, buf)
		for i := 0; i+1 < n; i += 2 {
			pcm = append(pcm, int16(binary.LittleEndian.Uint16(buf[i:])))
		}
		for len(pcm) >= chunkMax {
			cut := quietestCut(pcm)
			t.mu.Lock()
			first := t.tapFirst
			t.mu.Unlock()
			c := sttChunk{pts: ptsAdd(first, pos*90000/sttRate), pcm: append([]int16(nil), pcm[:cut]...)}
			select {
			case chunks <- c:
			default:
				<-chunks
				chunks <- c
				t.logOnce("behind", "the speech or translation server is too slow; some speech was skipped")
			}
			pos += int64(cut)
			pcm = append(pcm[:0], pcm[cut:]...)
		}
		if err != nil {
			return
		}
	}
}

// quietestCut returns where to cut pcm: the quietest 100 ms between
// chunkMin and chunkMax samples, so words are not split.
func quietestCut(pcm []int16) int {
	const win = sttRate / 10
	best, bestE := chunkMax, math.MaxFloat64
	for at := chunkMin; at+win <= chunkMax && at+win <= len(pcm); at += win / 2 {
		e := 0.0
		for _, s := range pcm[at : at+win] {
			e += float64(s) * float64(s)
		}
		if e < bestE {
			best, bestE = at+win/2, e
		}
	}
	return best
}

func rms(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	e := 0.0
	for _, s := range pcm {
		e += float64(s) * float64(s)
	}
	return math.Sqrt(e / float64(len(pcm)))
}

// translateLoop sends each chunk to speech-to-text, then the LLM, and adds
// the captions.
func (t *translator) translateLoop(chunks chan sttChunk) {
	lines, failed, since := 0, 0, time.Now()
	defer func() {
		if lines+failed > 0 {
			log.Printf("%s: translation: %d lines translated, %d parts failed", t.tag, lines, failed)
		}
	}()
	for c := range chunks {
		if time.Since(since) >= time.Minute {
			log.Printf("%s: translation: %d lines translated, %d parts failed in the last minute", t.tag, lines, failed)
			lines, failed, since = 0, 0, time.Now()
		}
		if t.ctx.Err() != nil {
			return
		}
		if rms(c.pcm) < silentRMS {
			continue
		}
		segs, err := t.transcribe(c.pcm)
		if err != nil {
			t.logOnce("stt", "speech-to-text failed: "+err.Error())
			failed++
			continue
		}
		if len(segs) == 0 {
			continue
		}
		texts := make([]string, len(segs))
		for i, s := range segs {
			texts[i] = s.Text
		}
		out, err := t.translate(texts)
		if err != nil {
			t.logOnce("llm", "translation failed: "+err.Error())
			failed++
			continue
		}
		lines += len(segs)
		for i, s := range segs {
			t.addCues(ptsAdd(c.pts, int64(s.Start*90000)), ptsAdd(c.pts, int64(s.End*90000)), out[i])
		}
	}
}

type sttSegment struct {
	Start        float64 `json:"start"`
	End          float64 `json:"end"`
	Text         string  `json:"text"`
	NoSpeechProb float64 `json:"no_speech_prob"`
}

// transcribe sends pcm to the speech-to-text server and returns the spoken
// segments, times in seconds from the chunk start.
func (t *translator) transcribe(pcm []int16) ([]sttSegment, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "chunk.wav")
	fw.Write(wav(pcm)) //nolint:errcheck // a bytes.Buffer
	for k, v := range map[string]string{"model": t.cfg.STTModel, "response_format": "verbose_json", "language": t.from, "temperature": "0"} {
		mw.WriteField(k, v) //nolint:errcheck
	}
	mw.Close()
	ctx, cancel := context.WithTimeout(t.ctx, t.cfg.delay/2)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.STTURL+"/v1/audio/transcriptions", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if t.cfg.sttKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.cfg.sttKey)
	}
	var res struct {
		Segments []sttSegment `json:"segments"`
	}
	if err := t.call(req, &res); err != nil {
		return nil, err
	}
	var out []sttSegment
	for _, s := range res.Segments {
		s.Text = strings.TrimSpace(s.Text)
		if s.Text != "" && s.NoSpeechProb < 0.6 && s.End > s.Start {
			out = append(out, s)
		}
	}
	return out, nil
}

// translate sends lines to the chat LLM and returns one translation each.
func (t *translator) translate(lines []string) ([]string, error) {
	type item struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	cues := make([]item, len(lines))
	for i, l := range lines {
		cues[i] = item{i + 1, l}
	}
	t.cmu.Lock()
	payload, _ := json.Marshal(map[string]any{"context": t.history, "cues": cues})
	t.cmu.Unlock()
	from, to := langName(t.from), langName(t.cfg.To)
	prompt := "You translate live TV subtitles from " + from + " to " + to + ".\n" +
		`You receive JSON with "context" (earlier lines and their translations, for reference only) and "cues" (the lines to translate).` + "\n" +
		"Rules:\n" +
		`- Translate every cue in "cues". Return exactly one translation for each cue, with the same id, in the same order.` + "\n" +
		"- Never merge, split, skip, or add cues. A cue can be part of a sentence that continues in the next cue. Translate only the part in that cue.\n" +
		fmt.Sprintf("- Keep each translation short enough to read as a subtitle: at most %d characters.\n", ccCols*ccRows) +
		"- Keep names as they are. Do not add notes or explanations.\n" +
		`Reply with JSON only, in this form: {"translations": [{"id": 1, "text": "..."}]}`
	body, _ := json.Marshal(map[string]any{
		"model": t.cfg.LLMModel, "temperature": 0,
		"messages": []map[string]string{{"role": "system", "content": prompt}, {"role": "user", "content": string(payload)}},
	})
	ctx, cancel := context.WithTimeout(t.ctx, t.cfg.delay/2)
	defer cancel()
	out, err := t.ask(ctx, body, len(lines))
	var bad badReply
	if errors.As(err, &bad) && ctx.Err() == nil {
		out, err = t.ask(ctx, body, len(lines)) // models sometimes break the JSON; one more try usually fits in time
	}
	if err != nil {
		return nil, err
	}
	t.cmu.Lock()
	for i := range lines {
		t.history = append(t.history, ctxLine{lines[i], out[i]})
	}
	if n := len(t.history); n > 4 {
		t.history = append([]ctxLine(nil), t.history[n-4:]...)
	}
	t.cmu.Unlock()
	return out, nil
}

// badReply is a reply that arrived but has no usable translations.
type badReply struct{ msg string }

func (e badReply) Error() string { return e.msg }

// ask sends one chat request and returns n translations.
func (t *translator) ask(ctx context.Context, body []byte, n int) ([]string, error) {
	type item struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.LLMURL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if t.cfg.llmKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.cfg.llmKey)
	}
	var res struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := t.call(req, &res); err != nil {
		return nil, err
	}
	if len(res.Choices) == 0 {
		return nil, badReply{"the reply has no message"}
	}
	content := res.Choices[0].Message.Content
	a := strings.Index(content, "{")
	if a < 0 {
		return nil, badReply{"the reply has no JSON"}
	}
	var got struct {
		Translations []item `json:"translations"`
	}
	// Decode reads one JSON value and ignores what follows (some models add
	// a stray "}" or a note after it).
	if err := json.NewDecoder(strings.NewReader(content[a:])).Decode(&got); err != nil {
		return nil, badReply{fmt.Sprintf("the reply JSON: %v", err)}
	}
	if len(got.Translations) != n {
		return nil, badReply{fmt.Sprintf("%d translations for %d lines", len(got.Translations), n)}
	}
	out := make([]string, n)
	for i, tr := range got.Translations {
		if tr.ID != i+1 || strings.TrimSpace(tr.Text) == "" {
			return nil, badReply{"the reply ids do not match"}
		}
		out[i] = strings.TrimSpace(tr.Text)
	}
	return out, nil
}

// call sends req and decodes a JSON reply into v. Error text never includes
// the server address (it can be private).
func (t *translator) call(req *http.Request, v any) error {
	resp, err := t.http.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("no answer in time")
		}
		return errors.New("server not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server answered %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v)
}

// wav wraps 16 kHz mono 16-bit samples in a WAV header.
func wav(pcm []int16) []byte {
	var b bytes.Buffer
	n := uint32(len(pcm) * 2)
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, 36+n) //nolint:errcheck
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(sttRate), uint32(sttRate * 2), uint16(2), uint16(16)} {
		binary.Write(&b, binary.LittleEndian, v) //nolint:errcheck
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, n)   //nolint:errcheck
	binary.Write(&b, binary.LittleEndian, pcm) //nolint:errcheck
	return b.Bytes()
}

// parsePAT returns the PMT PID of the first program.
func parsePAT(pl []byte) int {
	if len(pl) < 1 || int(pl[0])+1 >= len(pl) {
		return 0
	}
	s := pl[1+int(pl[0]):]
	if len(s) < 12 || s[0] != 0 {
		return 0
	}
	end := min(3+(int(s[1]&0x0f)<<8|int(s[2]))-4, len(s))
	for i := 8; i+4 <= end; i += 4 {
		if prog := int(s[i])<<8 | int(s[i+1]); prog != 0 {
			return int(s[i+2]&0x1f)<<8 | int(s[i+3])
		}
	}
	return 0
}

// parsePMT returns the first video PID and its stream type, and the first
// audio PID.
func parsePMT(pl []byte) (video int, vtype byte, audio int, ok bool) {
	if len(pl) < 1 || int(pl[0])+1 >= len(pl) {
		return
	}
	s := pl[1+int(pl[0]):]
	if len(s) < 12 || s[0] != 2 {
		return
	}
	end := min(3+(int(s[1]&0x0f)<<8|int(s[2]))-4, len(s))
	i := 12 + (int(s[10]&0x0f)<<8 | int(s[11]))
	for i+5 <= end {
		st, pid := s[i], int(s[i+1]&0x1f)<<8|int(s[i+2])
		switch st {
		case 0x1b, 0x02, 0x24, 0x01:
			if video == 0 {
				video, vtype = pid, st
			}
		case 0x0f, 0x11, 0x03, 0x04, 0x81, 0x87:
			if audio == 0 {
				audio = pid
			}
		}
		i += 5 + (int(s[i+3]&0x0f)<<8 | int(s[i+4]))
	}
	return video, vtype, audio, video != 0 || audio != 0
}

// pesPTS reads the PTS from the start of a PES, or unsetTS.
func pesPTS(pl []byte) int64 {
	if len(pl) < 14 || pl[0] != 0 || pl[1] != 0 || pl[2] != 1 || pl[7]&0x80 == 0 {
		return unsetTS
	}
	return readTS(pl[9:])
}

// addCaption removes the source's own captions from a video PES (whole TS
// packets), puts an SEI with pairs in (if any), and splits it into packets
// again. On anything unexpected, or when nothing changed, it returns pkts
// unchanged.
func addCaption(pkts []byte, pairs [][2]byte) []byte {
	if len(pkts) < tsPacket || len(pkts)%tsPacket != 0 {
		return pkts
	}
	pid := int(pkts[1]&0x1f)<<8 | int(pkts[2])
	var af []byte
	if pkts[3]&0x20 != 0 && pkts[4] > 0 {
		af = append([]byte(nil), pkts[5:5+int(pkts[4])]...)
	}
	var pes []byte
	for i := 0; i < len(pkts); i += tsPacket {
		p := pkts[i : i+tsPacket]
		if off := payloadAt(p); off > 0 {
			pes = append(pes, p[off:]...)
		}
	}
	if len(pes) < 9 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 {
		return pkts
	}
	hl := 9 + int(pes[8])
	if hl > len(pes) {
		return pkts
	}
	au, changed := stripCC(pes[hl:])
	if len(pairs) > 0 {
		var ok bool
		if au, ok = insertSEI(au, ccSEI(pairs)); ok {
			changed = true
		}
	}
	if !changed {
		return pkts
	}
	out := append(append([]byte(nil), pes[:hl]...), au...)
	if l := int(pes[4])<<8 | int(pes[5]); l != 0 {
		l += len(au) - len(pes[hl:])
		if l > 0xffff {
			l = 0 // allowed for video: "unbounded"
		}
		out[4], out[5] = byte(l>>8), byte(l)
	}
	return packetize(pid, af, out)
}

// packetize splits a PES into TS packets on pid. af is the first
// packet's adaptation field (PCR, keyframe flag) without its length byte.
// Continuity counters are left 0: the client-side splicer sets them.
func packetize(pid int, af, pes []byte) []byte {
	var out []byte
	first := true
	for first || len(pes) > 0 {
		var a []byte
		if first && af != nil {
			a = append([]byte(nil), af...)
		}
		space := tsPacket - 4
		if a != nil {
			space -= 1 + len(a)
		}
		n := min(space, len(pes))
		if stuff := space - n; stuff > 0 {
			switch {
			case a != nil:
				a = append(a, bytes.Repeat([]byte{0xff}, stuff)...)
			case stuff == 1:
				a = []byte{}
			default:
				a = append([]byte{0}, bytes.Repeat([]byte{0xff}, stuff-2)...)
			}
		}
		b1 := byte(pid>>8) & 0x1f
		if first {
			b1 |= 0x40
		}
		afc := byte(0x10)
		if a != nil {
			afc = 0x30
		}
		pkt := []byte{tsSync, b1, byte(pid), afc}
		if a != nil {
			pkt = append(append(pkt, byte(len(a))), a...)
		}
		pkt = append(pkt, pes[:n]...)
		out = append(out, pkt...)
		pes = pes[n:]
		first = false
	}
	return out
}
