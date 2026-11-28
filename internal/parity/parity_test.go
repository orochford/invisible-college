package parity

import "testing"

func TestNormalizeHTMLIgnoresFormattingOnly(t *testing.T) {
	py := `<script>var D = {"a": 1, "b": "xé"};</script>  <a href="/x?t=SECRET">It&#x27;s</a>`
	gs := "<script>var D = {\"a\":1,\"b\":\"xé\"};</script>\n<a href=\"/x?t=SECRET\">It&#39;s</a>"
	if ok, d := CompareHTML(py, gs, "SECRET"); !ok {
		t.Fatal(d)
	}
	if ok, _ := CompareHTML(`<b>12</b>`, `<b>13</b>`, ""); ok {
		t.Fatal("content change not caught")
	}
}

func TestCompareJSON(t *testing.T) {
	if ok, d := CompareJSON([]byte(`{"a": [1, 2.0], "b": "x"}`), []byte(`{"b":"x","a":[1,2]}`), ""); !ok {
		t.Fatal(d)
	}
	ok, d := CompareJSON([]byte(`{"a": [1, 2], "c": 1}`), []byte(`{"a":[1,3]}`), "")
	if ok || d == "" {
		t.Fatal("difference not reported")
	}
}
