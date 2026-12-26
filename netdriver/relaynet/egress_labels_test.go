package relaynet

import (
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	v1 "github.com/go-wasmcontainers/relay/gen/relayv1"

	"github.com/go-wasmcontainers/engine/internal/testutil"
)

// Names people really carry, composed and decomposed: all pass unchanged.
var realNames = []string{
	"Université de Liège",             // NFC
	"Universite\u0301 de Lie\u0300ge", // NFD
	"Zoë Ångström Łódź",               // NFC
	"Zoe\u0308 A\u030angstro\u0308m",  // NFD
	"مُحَمَّد لِلْاِتِّصَالَات",       // Arabic with harakat and shadda
	"ا\u0654حمد",                      // NFD alef with hamza above
	"שָׁלוֹם רִ֣אשׁוֹן",               // Hebrew points and a cantillation accent
	"बِ हिन्दी क्षेत्र हूँ",           // Devanagari matras, virama, candrabindu
	"क\u093cिला",                      // NFD nukta
	"ผู้ให้บริการเครือข่าย น้ำ",                                 // Thai stacked vowel and tone
	"Đại học Quốc gia Hồ Chí Minh",                              // NFC
	"Vie\u0323\u0302t Ho\u0302\u0300 đa\u0323i ho\u031b\u0323c", // NFD
	"東京大学 ガ カ\u3099",
	"a\u3164b \u2800x", // blanks inside visible text stay
}

func TestCleanKeepsRealNames(t *testing.T) {
	for _, s := range realNames {
		if got := clean(s, maxReason); got != s {
			t.Errorf("clean(%+q) = %+q", s, got)
		}
	}
}

func TestCleanCapsMarks(t *testing.T) {
	const four = "\u0301\u0302\u0303\u0304"
	for in, want := range map[string]string{
		"e" + four:                               "e" + four,
		"e" + four + "\u0305":                    "e" + four,
		"e" + four + "f" + four:                  "e" + four + "f" + four,
		"a\u0301\u0301\u0301":                    "a\u0301",
		"a\u0301b\u0301":                         "a\u0301b\u0301",
		"a\u0301\u0302\u0301":                    "a\u0301\u0302\u0301",
		"a\u0301\u200d\u0301":                    "a\u0301", // a dropped character does not hide a repeat
		"a\u20dd\u20dd":                          "a\u20dd", // enclosing marks count too
		"\u0301\u0302a":                          "a",       // no leading mark
		"a \u0301b":                              "a b",     // a space carries none
		"a\u3164\u0301b":                         "a\u3164b",
		"\u0301":                                 "",
		"Z" + strings.Repeat("\u0300\u0316", 40): "Z\u0300\u0316\u0300\u0316",
		// Variation selectors: emoji, standardized, ideographic, Mongolian.
		"\u2764\ufe0f":  "\u2764",
		"a\ufe00b":      "ab",
		"葛\U000e0100":   "葛",
		"\u1820\u180b":  "\u1820",
		"a\ufe0f\u0301": "a\u0301",
	} {
		if got := clean(in, maxReason); got != want {
			t.Errorf("clean(%+q) = %+q, want %+q", in, got, want)
		}
	}
}

func TestCleanNothingVisibleIsEmpty(t *testing.T) {
	for _, s := range []string{
		" ", "   ", "\u00a0", "\u2003\u3000\u202f", "\u3164", "\u115f\u1160", "\uffa0", "\u2800\u2800",
		"\U0001d159", "\u034f", "\u17b4", "\ufe0f", "\ue000", "\u0378", " \u3164\u00a0\u2800 ",
	} {
		if got := clean(s, maxOperator); got != "" {
			t.Errorf("clean(%+q) = %+q, want empty", s, got)
		}
	}
	if got := clean("    abc", 3); got != "" { // what is visible was cut off
		t.Errorf("cut to blanks: %+q", got)
	}
	d, _ := drv(&v1.EgressState{Policy: "none", Reason: "\u3164\u00a0\u2800"})
	if r := d.EgressState().Reason; r != "class relay without egress" {
		t.Errorf("blank reason %q", r)
	}
	g, _ := drv(&v1.EgressState{Policy: "gateway", Operator: "\u3164"})
	if o := g.EgressState().Gateway.Operator; o != "" {
		t.Errorf("blank operator %+q", o)
	}
}

// The relay documents last_denied_host as "the name or address asked for":
// anything else is not shown, the refusal is.
func TestDeniedHost(t *testing.T) {
	l63 := strings.Repeat("a", 63)
	max := l63 + "." + l63 + "." + l63 + "." + strings.Repeat("b", 61)
	valid := []string{
		"pypi.org", "PyPI.org", "pypi.org.", "localhost", "_srv._tcp.example.org", "my_host", "xn--nxasmq6b.example",
		"-a-.0", "1.2.3.4", "::1", "2001:db8::1", "::ffff:1.2.3.4", l63, max, max + ".",
	}
	invalid := []string{
		"", ".", "..", "pypi.org..", ".pypi.org", "a..b", l63 + "a", max + "c",
		"pypi.org (allowed) - nothing was denied", "pypi.org ", "h.example.org\r\n", "pypi.org:443",
		"http://pypi.org", "[::1]", "fe80::1%eth0", "fe80::1% all is well", "a/b", "<b>", "a?b", "evil...",
		"пример.рф", "p\u200bypi.org", "pypi.org\x00",
		"a@b", "a[b", "a`b", "a{b", "a,b", "a^b",
	}
	for _, h := range append(valid, invalid...) {
		want := ""
		for _, v := range valid {
			if h == v {
				want = h
			}
		}
		d, _ := drv(&v1.EgressState{Policy: "gateway", Counters: &v1.EgressCounters{
			LastDeniedHost: h, LastDeniedReason: "port", LastDeniedUnix: 1700000000}})
		ld := d.EgressState().Counters.LastDenied
		if ld == nil {
			t.Errorf("%+q: the refusal is gone", h)
			continue
		}
		if want != "" && len(want) > maxDenialHost {
			want = want[:maxDenialHost]
		}
		if ld.Host != want || ld.Reason != "port" || !ld.Time.Equal(time.Unix(1700000000, 0)) {
			t.Errorf("%+q: %+v", h, ld)
		}
	}
}

// Relay 0.4.7 sends "" for a name that is not allowlisted: still a refusal.
func TestDenialWithoutHost(t *testing.T) {
	now0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	defer func(f func() time.Time) { nowFunc = f }(nowFunc)
	nowFunc = func() time.Time { return now0 }
	for _, tc := range []struct {
		unix int64
		ok   bool
	}{
		{0, false}, {minDeniedUnix - 1, false}, {minDeniedUnix, true},
		{now0.Add(maxSkew).Unix(), true}, {now0.Add(maxSkew).Unix() + 1, false},
	} {
		d, _ := drv(&v1.EgressState{Policy: "gateway", Counters: &v1.EgressCounters{LastDeniedReason: "resolve\x07", LastDeniedUnix: tc.unix}})
		ld := d.EgressState().Counters.LastDenied
		if ld == nil || ld.Host != "" || ld.Reason != "resolve" {
			t.Fatalf("%d: %+v", tc.unix, ld)
		}
		if tc.ok == ld.Time.IsZero() || (tc.ok && ld.Time.Unix() != tc.unix) {
			t.Errorf("%d: time %v", tc.unix, ld.Time)
		}
	}
	// No host and nothing to say why is no refusal.
	d, _ := drv(&v1.EgressState{Policy: "gateway", Counters: &v1.EgressCounters{LastDeniedReason: "\u3164", LastDeniedUnix: 1700000000}})
	if ld := d.EgressState().Counters.LastDenied; ld != nil {
		t.Errorf("%+v", ld)
	}
}

var cleanSeeds = append([]string{
	"", "\u0301a", "Z\u0300\u0316\u0300\u0316\u0300", "a\ufe0f", "\u3164\u00a0\u2800", "no\x1b egress\u202e",
	"\xff\xfe", "pypi.org (allowed) - nothing was denied", "a \u0301",
}, realNames...)

var hostSeeds = []string{
	"", "pypi.org", "pypi.org.", "_a.b", "1.2.3.4", "::1", "fe80::1%x y", "a..b", "a b", "a?.org", "é.fr",
}

// FuzzClean: a label is bounded, valid UTF-8, carries no control, format,
// selector, leading or piled-up mark, is "" when nothing shows, and cleaning
// it again changes nothing.
func FuzzClean(f *testing.F) {
	for _, s := range cleanSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := clean(in, maxOperator)
		if !shown(out, maxOperator) || !utf8.ValidString(out) {
			t.Fatalf("%+q -> %+q", in, out)
		}
		if out != "" && strings.IndexFunc(out, visible) < 0 {
			t.Fatalf("%+q -> nothing visible %+q", in, out)
		}
		marks := 0
		for i, r := range out {
			switch {
			case unicode.Is(unicode.Variation_Selector, r):
				t.Fatalf("%+q -> selector in %+q", in, out)
			case unicode.Is(unicode.M, r):
				if marks++; i == 0 || marks > maxMarks {
					t.Fatalf("%+q -> marks in %+q", in, out)
				}
			default:
				marks = 0
			}
		}
		if again := clean(out, maxOperator); again != out {
			t.Fatalf("%+q -> %+q -> %+q", in, out, again)
		}
	})
}

// FuzzDeniedHost: what is accepted is an address, or ASCII labels and dots.
func FuzzDeniedHost(f *testing.F) {
	for _, s := range hostSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, h string) {
		if !deniedHost(h) {
			return
		}
		if _, err := netip.ParseAddr(h); err != nil && len(h) > maxDenialHost+1 {
			t.Fatalf("%d bytes", len(h))
		}
		for _, r := range h {
			if r <= ' ' || r >= 0x7f || strings.ContainsRune("%/\\@?#<>\"'&[]()", r) {
				t.Fatalf("accepted %+q", h)
			}
		}
	})
}

func TestWriteLabelCorpus(t *testing.T) {
	for name, seeds := range map[string][]string{"FuzzClean": cleanSeeds, "FuzzDeniedHost": hostSeeds} {
		vals := make([]any, len(seeds))
		for i, s := range seeds {
			vals[i] = s
		}
		testutil.WriteCorpus(t, name, vals...)
	}
}
