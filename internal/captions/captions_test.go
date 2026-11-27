package captions

import (
	"net/url"
	"strings"
	"testing"
)

const vttSample = "\xef\xbb\xbfWEBVTT - lecture\nKind: captions\n\nNOTE this is a comment\nthat spans lines\n\nSTYLE\n::cue { color: red }\n\n1\n00:00:01.000 --> 00:00:04.200 align:start position:10%\n<v Ada>Welcome to the <b>lecture</b> &amp; demo.</v>\n\n00:04.500 --> 00:07.000\nToday: <c.yellow>graphs</c>\nand trees.\n\n01:00:00.000 --> 01:00:02.500\nOne hour in.\n"

func TestParseVTT(t *testing.T) {
	cues, err := Parse([]byte(vttSample), "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Cue{
		{1000, 4200, "Welcome to the lecture & demo."},
		{4500, 7000, "Today: graphs and trees."},
		{3600000, 3602500, "One hour in."},
	}
	if len(cues) != len(want) {
		t.Fatalf("cues = %+v", cues)
	}
	for i := range want {
		if cues[i] != want[i] {
			t.Errorf("cue %d = %+v, want %+v", i, cues[i], want[i])
		}
	}
}

func TestParseSRT(t *testing.T) {
	srt := "1\r\n00:00:01,500 --> 00:00:03,000\r\n<i>Hello</i> there\r\n\r\n2\r\n00:00:03,100 --> 00:00:05,000\r\n{\\an8}General Kenobi\r\n\r\n"
	if Detect([]byte(srt), "") != SRT {
		t.Fatal("SRT not detected")
	}
	cues, err := Parse([]byte(srt), SRT)
	if err != nil || len(cues) != 2 || cues[0].Text != "Hello there" || cues[1].Text != "General Kenobi" || cues[0].StartMs != 1500 {
		t.Fatalf("cues = %+v err = %v", cues, err)
	}
}

func TestParseTTML(t *testing.T) {
	ttml := `<?xml version="1.0"?>
<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttp="http://www.w3.org/ns/ttml#parameter" ttp:tickRate="10000000" ttp:frameRate="25">
 <body><div>
  <p begin="00:00:01.000" end="00:00:02.500">First<br/>line</p>
  <p begin="30000000t" dur="15000000t">Tick timing</p>
  <p begin="00:00:10:12" end="12.5s">Frame timing</p>
  <p begin="1500ms" end="2s">Offset ms</p>
 </div></body></tt>`
	cues, err := Parse([]byte(ttml), "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]int{}
	for _, c := range cues {
		got[c.Text] = [2]int{c.StartMs, c.EndMs}
	}
	want := map[string][2]int{
		"First line":   {1000, 2500},
		"Tick timing":  {3000, 4500},
		"Frame timing": {10480, 12500},
		"Offset ms":    {1500, 2000},
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q = %v, want %v (all: %v)", k, got[k], v, got)
		}
	}
}

func TestCleanMergesRollingCaptions(t *testing.T) {
	in := []Cue{
		{0, 1000, "so the"},
		{1000, 2000, "so the main idea"},
		{2000, 3000, "so the main idea is"},
		{3000, 4000, "so the main idea is"},
		{9000, 10000, "something new"},
		{500, 900, "   "},
		{-5, 10, "bad start"},
	}
	out := Clean(in)
	if len(out) != 2 || out[0].Text != "so the main idea is" || out[0].EndMs != 4000 || out[1].Text != "something new" {
		t.Fatalf("out = %+v", out)
	}
}

func TestCleanTruncatesByCharacter(t *testing.T) {
	out := Clean([]Cue{{0, 1, strings.Repeat("é", 1500)}})
	if n := len([]rune(out[0].Text)); n != 1000 {
		t.Fatalf("runes = %d", n)
	}
}

func TestUnknownFormat(t *testing.T) {
	if _, err := Parse([]byte("<html>not captions</html>"), ""); err == nil {
		t.Fatal("expected an error")
	}
	if Detect([]byte("x"), "file.vtt") != VTT || Detect([]byte("x"), "a.dfxp") != TTML {
		t.Fatal("name-based detection")
	}
}

func TestHLS(t *testing.T) {
	base, _ := url.Parse("https://cdn.example/v/master.m3u8")
	master := `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",URI="audio/en.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="EN",URI="subs/en.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="Kiswahili",LANGUAGE="sw",URI="https://other.example/sw.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1000000,SUBTITLES="subs"
video/720p.m3u8`
	tracks := HLSSubtitles([]byte(master), base)
	if len(tracks) != 2 || tracks[0].URL != "https://cdn.example/v/subs/en.m3u8" || tracks[0].Lang != "en" || !tracks[0].Segmented {
		t.Fatalf("tracks = %+v", tracks)
	}

	mbase, _ := url.Parse(tracks[0].URL)
	media := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nseg0.vtt\n#EXTINF:6,\nseg1.webvtt\n#EXT-X-ENDLIST\n"
	segs := HLSSegments([]byte(media), mbase)
	if len(segs) != 2 || segs[0] != "https://cdn.example/v/subs/seg0.vtt" {
		t.Fatalf("segs = %v", segs)
	}
	// A playlist with any media segment is refused outright.
	if s := HLSSegments([]byte("#EXTM3U\nseg0.vtt\nseg1.ts\n"), mbase); s != nil {
		t.Fatalf("media segments must never be listed: %v", s)
	}
	if s := HLSSegments([]byte("#EXTM3U\nsub0.m4s\n"), mbase); s != nil {
		t.Fatalf("fMP4 subtitle segments are not fetched: %v", s)
	}
}

func TestJoinSegmentsUsesTimestampMap(t *testing.T) {
	seg0 := []byte("WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\n\n00:00:01.000 --> 00:00:02.000\nfirst\n")
	seg1 := []byte("WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:1440000,LOCAL:00:00:00.000\n\n00:00:00.500 --> 00:00:01.500\nsecond\n")
	cues := JoinSegments([][]byte{seg0, seg1})
	// seg0 offset 10 s, seg1 offset 16 s; normalised to seg0, seg1 shifts by 6 s.
	if len(cues) != 2 || cues[0].StartMs != 1000 || cues[1].StartMs != 6500 {
		t.Fatalf("cues = %+v", cues)
	}
}

func TestDASH(t *testing.T) {
	base, _ := url.Parse("https://cdn.example/show/manifest.mpd")
	mpd := `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011">
 <BaseURL>https://media.example/show/</BaseURL>
 <Period>
  <AdaptationSet mimeType="video/mp4"><Representation id="v"><BaseURL>video.mp4</BaseURL></Representation></AdaptationSet>
  <AdaptationSet contentType="text" mimeType="text/vtt" lang="en">
   <Representation id="en"><BaseURL>subs/en.vtt</BaseURL></Representation>
  </AdaptationSet>
  <AdaptationSet mimeType="application/ttml+xml" lang="fr">
   <Representation id="fr"><BaseURL>subs/fr.ttml</BaseURL></Representation>
  </AdaptationSet>
  <AdaptationSet contentType="text" mimeType="application/mp4" lang="de">
   <Representation id="de"><BaseURL>subs/de.mp4</BaseURL></Representation>
  </AdaptationSet>
 </Period>
</MPD>`
	tracks := DASHSubtitles([]byte(mpd), base)
	if len(tracks) != 2 {
		t.Fatalf("tracks = %+v (video and fMP4 text must be excluded)", tracks)
	}
	if tracks[0].URL != "https://media.example/show/subs/en.vtt" || tracks[0].Lang != "en" || tracks[1].URL != "https://media.example/show/subs/fr.ttml" {
		t.Fatalf("tracks = %+v", tracks)
	}
}

func TestCleanDropsPunctuationOnlyCues(t *testing.T) {
	out := Clean([]Cue{{0, 1000, "."}, {1000, 2000, "…  ?!"}, {2000, 3000, "♪ ♪"}, {3000, 4000, "Habari."}, {4000, 5000, "42"}})
	if len(out) != 2 || out[0].Text != "Habari." || out[1].Text != "42" {
		t.Fatalf("out = %+v", out)
	}
}
