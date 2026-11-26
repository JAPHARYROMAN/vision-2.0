package sitemap

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"testing"
)

const videoSitemap = `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"
        xmlns:video="http://www.google.com/schemas/sitemap-video/1.1">
  <url>
    <loc>https://videos.example.org/watch/1</loc>
    <lastmod>2026-11-01</lastmod>
    <video:video>
      <video:thumbnail_loc>https://videos.example.org/t/1.jpg</video:thumbnail_loc>
      <video:title>Grilling steaks &amp; more</video:title>
      <video:description>How to grill.</video:description>
      <video:content_loc>https://cdn.example.org/1.mp4</video:content_loc>
      <video:player_loc>https://videos.example.org/embed/1</video:player_loc>
      <video:duration>600</video:duration>
      <video:publication_date>2026-10-01T10:00:00+00:00</video:publication_date>
      <video:family_friendly>no</video:family_friendly>
      <video:restriction relationship="allow">TZ KE ug</video:restriction>
      <video:live>no</video:live>
    </video:video>
  </url>
  <url><loc>https://videos.example.org/about</loc></url>
  <url><loc></loc></url>
</urlset>`

func TestVideoSitemap(t *testing.T) {
	r, err := Parse([]byte(videoSitemap))
	if err != nil {
		t.Fatal(err)
	}
	if r.IsIndex || len(r.URLs) != 2 {
		t.Fatalf("result = %+v (empty <loc> must be dropped)", r)
	}
	u := r.URLs[0]
	if u.Loc != "https://videos.example.org/watch/1" || u.LastMod != "2026-11-01" || len(u.Videos) != 1 {
		t.Fatalf("url = %+v", u)
	}
	v := u.Videos[0]
	if v.Title != "Grilling steaks & more" || v.PlayerLoc != "https://videos.example.org/embed/1" || v.DurationSec != 600 || v.Live {
		t.Fatalf("video = %+v", v)
	}
	if v.FamilyFriendly == nil || *v.FamilyFriendly {
		t.Fatal("family_friendly=no not parsed")
	}
	if v.Restriction == nil || !v.Restriction.Allow || strings.Join(v.Restriction.Countries, ",") != "TZ,KE,UG" {
		t.Fatalf("restriction = %+v", v.Restriction)
	}
	if len(r.URLs[1].Videos) != 0 {
		t.Fatal("plain URL should have no videos")
	}
}

func TestSitemapIndex(t *testing.T) {
	r, err := Parse([]byte(`<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<sitemap><loc>https://e.example/s1.xml</loc><lastmod>2026-01-01</lastmod></sitemap>
<sitemap><loc>https://e.example/s2.xml.gz</loc></sitemap></sitemapindex>`))
	if err != nil {
		t.Fatal(err)
	}
	if !r.IsIndex || len(r.Sitemaps) != 2 || r.Sitemaps[1] != "https://e.example/s2.xml.gz" {
		t.Fatalf("index = %+v", r)
	}
}

func TestNotASitemap(t *testing.T) {
	for _, body := range []string{"<html><body>hi</body></html>", "plain text", "", `<rss version="2.0"></rss>`} {
		if _, err := Parse([]byte(body)); err != ErrNotSitemap {
			t.Errorf("%q: err = %v, want ErrNotSitemap", body, err)
		}
	}
}

func TestTruncatedSitemapKeepsParsedEntries(t *testing.T) {
	r, err := Parse([]byte(`<urlset><url><loc>https://a.example/1</loc></url><url><loc>https://a.example/2`))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.URLs) != 1 {
		t.Fatalf("urls = %+v", r.URLs)
	}
}

func TestURLCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("<urlset>")
	for i := 0; i < MaxURLs+10; i++ {
		fmt.Fprintf(&b, "<url><loc>https://a.example/%d</loc></url>", i)
	}
	b.WriteString("</urlset>")
	r, _ := Parse([]byte(b.String()))
	if len(r.URLs) != MaxURLs {
		t.Fatalf("urls = %d, want %d", len(r.URLs), MaxURLs)
	}
}

func TestDecompress(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(videoSitemap))
	zw.Close()
	out, err := Decompress(buf.Bytes())
	if err != nil || string(out) != videoSitemap {
		t.Fatalf("gzip round trip failed: %v", err)
	}
	plain, err := Decompress([]byte("<urlset/>"))
	if err != nil || string(plain) != "<urlset/>" {
		t.Fatal("plain body must pass through")
	}
	if _, err := Decompress([]byte{0x1f, 0x8b, 0, 1, 2}); err == nil {
		t.Fatal("corrupt gzip must fail")
	}
}

func TestDecompressBombIsRejected(t *testing.T) {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zero := make([]byte, 1<<20)
	for i := 0; i < 51; i++ {
		zw.Write(zero)
	}
	zw.Close()
	if _, err := Decompress(buf.Bytes()); err == nil {
		t.Fatal("51 MiB uncompressed must be rejected")
	}
}
