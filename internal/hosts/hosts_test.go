package hosts

import "testing"

func TestPlanPicksTheRightRule(t *testing.T) {
	cases := []struct {
		page, embed, host, url string
	}{
		{"https://blog.example/post", "https://www.youtube.com/embed/dQw4w9WgXcQ", "youtube",
			"https://www.youtube.com/oembed?format=json&url=https%3A%2F%2Fwww.youtube.com%2Fwatch%3Fv%3DdQw4w9WgXcQ"},
		{"https://www.youtube.com/watch?feature=x&v=dQw4w9WgXcQ", "", "youtube",
			"https://www.youtube.com/oembed?format=json&url=https%3A%2F%2Fwww.youtube.com%2Fwatch%3Fv%3DdQw4w9WgXcQ"},
		{"https://youtu.be/dQw4w9WgXcQ", "", "youtube",
			"https://www.youtube.com/oembed?format=json&url=https%3A%2F%2Fwww.youtube.com%2Fwatch%3Fv%3DdQw4w9WgXcQ"},
		{"https://site.example/x", "https://player.vimeo.com/video/76979871?h=1", "vimeo",
			"https://vimeo.com/api/oembed.json?url=https%3A%2F%2Fvimeo.com%2F76979871"},
		{"https://tube.example/videos/watch/9c9de5e8-0a1e-484a-b099-e80766180a6d", "", "peertube",
			"https://tube.example/api/v1/videos/9c9de5e8-0a1e-484a-b099-e80766180a6d"},
		{"https://tube.example/w/s3WH3wgB9qJu7tK94uqNWd", "", "peertube",
			"https://tube.example/api/v1/videos/s3WH3wgB9qJu7tK94uqNWd"},
		{"https://archive.org/details/night_of_the_living_dead", "https://archive.org/embed/night_of_the_living_dead", "archive",
			"https://archive.org/metadata/night_of_the_living_dead"},
		{"https://uni.example.edu/lecture/7", "", "generic", "https://uni.example.edu/lecture/7"},
	}
	for _, c := range cases {
		got := Plan(c.page, c.embed)
		if got.Host != c.host || got.URL != c.url {
			t.Errorf("Plan(%s, %s) = %s %s; want %s %s", c.page, c.embed, got.Host, got.URL, c.host, c.url)
		}
	}
}

func TestInterpretations(t *testing.T) {
	yt := Plan("", "https://www.youtube.com/embed/dQw4w9WgXcQ")
	vm := Plan("", "https://player.vimeo.com/video/76979871")
	pt := Plan("https://tube.example/w/abcdefgh12", "")
	ia := Plan("https://archive.org/details/x1", "")
	gen := Plan("https://site.example/v/1", "")

	cases := []struct {
		name   string
		c      Check
		status int
		body   string
		want   Verdict
	}{
		{"yt ok", yt, 200, "", Alive},
		{"yt embedding disabled", yt, 401, "", Alive},
		{"yt removed", yt, 404, "", Dead},
		{"yt bad request", yt, 400, "", Dead},
		{"yt rate limited", yt, 429, "", Unknown},
		{"vimeo ok", vm, 200, "", Alive},
		{"vimeo privacy", vm, 403, "", Unknown},
		{"vimeo gone", vm, 404, "", Dead},
		{"pt public", pt, 200, `{"privacy":{"id":1}}`, Alive},
		{"pt now private", pt, 200, `{"privacy":{"id":3}}`, Dead},
		{"pt garbage", pt, 200, `<html>`, Unknown},
		{"pt deleted", pt, 404, "", Dead},
		{"ia ok", ia, 200, `{"files":[{}],"metadata":{}}`, Alive},
		{"ia missing", ia, 200, ` {} `, Dead},
		{"ia dark", ia, 200, `{"is_dark":true}`, Dead},
		{"ia 5xx", ia, 503, "", Unknown},
		{"generic ok", gen, 200, "<h1>Watch</h1>", Alive},
		{"generic soft 404", gen, 200, "<p>Sorry, this video has been REMOVED.</p>", Dead},
		{"generic gone", gen, 410, "", Dead},
		{"generic server error", gen, 502, "", Unknown},
	}
	for _, c := range cases {
		if got := c.c.Interpret(c.status, []byte(c.body)); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if gen.Definitive || !yt.Definitive {
		t.Error("only API-backed rules are definitive")
	}
}

func TestLookalikeHostsUseGenericRule(t *testing.T) {
	for _, u := range []string{
		"https://youtube.com.evil.example/embed/dQw4w9WgXcQ",
		"http://www.youtube.com/embed/dQw4w9WgXcQ",
		"https://archive.org.evil.example/details/x",
	} {
		if c := Plan(u, ""); c.Host != "generic" {
			t.Errorf("%s matched %s", u, c.Host)
		}
	}
}
