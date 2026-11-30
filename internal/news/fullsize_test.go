package news

import "testing"

func TestFullSizeURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://blogger.googleusercontent.com/img/b/R29v/AVvX/s72-c/MJ12.png":                      "https://blogger.googleusercontent.com/img/b/R29v/AVvX/s1600/MJ12.png",
		"https://blogger.googleusercontent.com/img/b/R29v/AVvX/s72-w583-h264-c/Mogul%20Balloon.jpg": "https://blogger.googleusercontent.com/img/b/R29v/AVvX/s1600/Mogul%20Balloon.jpg",
		"https://1.bp.blogspot.com/-abc/XYZ/AAAA/def/s72-c/pic.jpg":                                 "https://1.bp.blogspot.com/-abc/XYZ/AAAA/def/s1600/pic.jpg",
		"https://blogger.googleusercontent.com/img/a/AVvXsEi=s72-c":                                 "https://blogger.googleusercontent.com/img/a/AVvXsEi=s1600",
		"https://lh3.googleusercontent.com/abc=w640-h400-p-k-no-nu":                                 "https://lh3.googleusercontent.com/abc=s1600",
		"https://example.com/s72-c/pic.jpg":                                                         "https://example.com/s72-c/pic.jpg",
		"https://blogger.googleusercontent.com/img/b/R29v/AVvX/MJ12.png":                            "https://blogger.googleusercontent.com/img/b/R29v/AVvX/MJ12.png",
	} {
		if got := FullSizeURL(in); got != want {
			t.Errorf("FullSizeURL(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}
