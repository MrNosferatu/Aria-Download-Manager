package routing

import "testing"

func TestNameFromURI(t *testing.T) {
	cases := map[string]string{
		"https://x.org/a/b/file%20one.zip?x=1": "file one.zip",
		"https://x.org":                         "",
		"https://x.org/dir/":                    "dir",
		"magnet:?xt=urn":                        "",
		"plain/name.iso?q":                      "name.iso",
		"https://x.org/100%":                    "100%",
	}
	for in, want := range cases {
		if got := NameFromURI(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"a.tar.gz": "gz", ".bashrc": "", "x/.y": "", "noext": "", "a..b": "b", "dir.d/file": ""} {
		if got := ExtensionOf(in); got != want {
			t.Errorf("ext %q: got %q want %q", in, got, want)
		}
	}
}
