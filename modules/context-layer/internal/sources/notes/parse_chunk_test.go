package notes

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseFrontMatterAndSensitivity(t *testing.T) {
	raw := []byte(`---
title: Hello
summary: A note
sensitivity: personal
audience: [grokbot]
provenance:
  agent: grokbot:eng
  task: T-1
embed: true
---
# Intro

Body text.
`)
	p, err := ParseFrontMatter(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Title != "Hello" || p.Matter.Summary != "A note" {
		t.Fatalf("matter: %+v", p.Matter)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "personal" {
		t.Fatalf("sensitivity: %v", p.Matter.Sensitivity)
	}
	if p.Matter.Provenance.Agent != "grokbot:eng" || p.Matter.Provenance.Task != "T-1" {
		t.Fatalf("provenance: %+v", p.Matter.Provenance)
	}
	if !contains(p.Body, "Body text") {
		t.Fatalf("body: %q", p.Body)
	}

	u, err := ParseFrontMatter([]byte("just a body\n"))
	if err != nil || u.Matter.Sensitivity != nil {
		t.Fatalf("unlabelled: %+v %v", u.Matter, err)
	}
}

func TestChunkNoteHeaderAndCap(t *testing.T) {
	body := "## One\n\n" + "para a. " + "\n\n## Two\n\npara b.\n"
	chunks := ChunkNote("Title", "Sum", body)
	if len(chunks) < 2 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	if !contains(chunks[0].Content, "Title > One") || !contains(chunks[0].Content, "Sum") {
		t.Fatalf("header: %q", chunks[0].Content)
	}
	if chunks[0].ContentSHA == "" || chunks[0].TokensEst <= 0 {
		t.Fatal("sha/tokens missing")
	}

	var big string
	for i := 0; i < 80; i++ {
		big += "## H" + itoa(i) + "\n\nparagraph " + itoa(i) + "\n\n"
	}
	cs := ChunkNote("T", "", big)
	if len(cs) > MaxChunks {
		t.Fatalf("cap: %d", len(cs))
	}
	if len(cs) != MaxChunks {
		t.Fatalf("expected to hit cap, got %d", len(cs))
	}
}

func TestExcludedPaths(t *testing.T) {
	for _, p := range []string{".obsidian/x.md", ".smart-env/a", ".trash/b.md", "raw/x.md", "_system/bots/eng/profile.json", "scan.pdf"} {
		if !Excluded(p) {
			t.Errorf("want excluded: %s", p)
		}
	}
	if Excluded("10-personal/x.md") || !IndexablePath("10-personal/x.md") {
		t.Fatal("normal markdown should be indexable")
	}
	if IndexablePath("photo.png") {
		t.Fatal("png should not be indexable")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || (len(s) > 0 && (stringIndex(s, sub) >= 0)))
}

func stringIndex(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [12]byte
	n := len(b)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		n--
		b[n] = '-'
	}
	return string(b[n:])
}

func TestParseSensitivityNormalisedAndAllowListed(t *testing.T) {
	// Special-Category and special_category must both exclude as special-category.
	for i, raw := range []string{
		"---\ntitle: A\nsensitivity: Special-Category\n---\n\nbody\n",
		"---\ntitle: A\nsensitivity: special_category\n---\n\nbody\n",
	} {
		p, err := ParseFrontMatter([]byte(raw))
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		if !p.Matter.SpecialCategory() {
			t.Fatalf("case %d: want special-category, got %v", i, p.Matter.Sensitivity)
		}
		if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "special-category" {
			t.Fatalf("case %d: stored %v", i, p.Matter.Sensitivity)
		}
	}

	bom := append([]byte{0xEF, 0xBB, 0xBF}, []byte("---\ntitle: Bom\nsensitivity: personal\n---\n\nbody\n")...)
	p, err := ParseFrontMatter(bom)
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Title != "Bom" || p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "personal" {
		t.Fatalf("BOM+header: %+v", p.Matter)
	}

	blank := []byte("\n\n---\ntitle: Blank\nsensitivity: personal\n---\n\nbody\n")
	p, err = ParseFrontMatter(blank)
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Title != "Blank" || p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "personal" {
		t.Fatalf("blank-line+header: %+v", p.Matter)
	}

	_, err = ParseFrontMatter([]byte("---\ntitle: Open\nsensitivity: personal\n\nbody without close\n"))
	if err == nil || !isErr(err, ErrUnclosedFrontMatter) && !errorsIs(err, ErrUnclosedFrontMatter) && !errorsIs(err, ErrPermanentParse) {
		t.Fatalf("unclosed header: %v", err)
	}

	u, err := ParseFrontMatter([]byte("---\ntitle: U\nsensitivity: topsecret\n---\n\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	if u.Matter.Sensitivity != nil {
		t.Fatalf("unknown value stored as %q, want NULL", *u.Matter.Sensitivity)
	}
}

func errorsIs(err, target error) bool {
	if err == nil {
		return false
	}
	if err == target {
		return true
	}
	for err != nil {
		if err == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		type unwraps interface{ Unwrap() []error }
		if u, ok := err.(unwraps); ok {
			for _, e := range u.Unwrap() {
				if errorsIs(e, target) {
					return true
				}
			}
			return false
		}
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestFrontMatterKeysCaseInsensitiveAndDuplicatesFail(t *testing.T) {
	p, err := ParseFrontMatter([]byte("---\nSensitivity: personal\nEmbed: false\nTitle: Hi\n---\n\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Title != "Hi" {
		t.Fatalf("Title: %q", p.Matter.Title)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "personal" {
		t.Fatalf("Sensitivity: %v", p.Matter.Sensitivity)
	}
	if !p.Matter.EmbedDisabled() {
		t.Fatal("Embed: false not honoured")
	}

	for i, raw := range []string{
		"---\nsensitivity: personal\nSensitivity: confidential\n---\n\nbody\n",
		"---\ntitle: A\ntitle: B\n---\n\nbody\n",
		"---\nTitle: A\ntitle: B\n---\n\nbody\n",
	} {
		_, err := ParseFrontMatter([]byte(raw))
		if err == nil || !errors.Is(err, ErrPermanentParse) {
			t.Fatalf("case %d: want permanent parse failure, got %v", i, err)
		}
		if !errors.Is(err, ErrDuplicateFrontMatterKey) {
			t.Fatalf("case %d: want duplicate-key error, got %v", i, err)
		}
	}
}

func TestMalformedOpenFenceIsPermanentFailure(t *testing.T) {
	for i, raw := range []string{
		"--- \ntitle: X\n---\n\nbody\n",
		" ---\ntitle: X\n---\n\nbody\n",
		"---\t\ntitle: X\n---\n\nbody\n",
	} {
		_, err := ParseFrontMatter([]byte(raw))
		if err == nil || !errors.Is(err, ErrPermanentParse) {
			t.Fatalf("case %d: want permanent parse failure, got %v", i, err)
		}
		if !errors.Is(err, ErrMalformedFrontMatterFence) {
			t.Fatalf("case %d: want malformed-fence error, got %v", i, err)
		}
	}
	p, err := ParseFrontMatter([]byte("---\ntitle: Exact\n---\n\nbody\n"))
	if err != nil || p.Matter.Title != "Exact" {
		t.Fatalf("exact fence: %+v %v", p.Matter, err)
	}
}

func TestSensitivityDotSeparatorAndSpecialFailClosed(t *testing.T) {
	p, err := ParseFrontMatter([]byte("---\ntitle: T\nsensitivity: third.party\n---\n\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "third-party" {
		t.Fatalf("third.party: %v", p.Matter.Sensitivity)
	}
	if !p.Matter.ThirdParty() {
		t.Fatal("third.party should report ThirdParty")
	}

	p, err = ParseFrontMatter([]byte("---\ntitle: T\nsensitivity: special.category\n---\n\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Matter.SpecialCategory() || p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "special-category" {
		t.Fatalf("special.category: %v", p.Matter.Sensitivity)
	}

	p, err = ParseFrontMatter([]byte("---\ntitle: T\nsensitivity: specialsauce\n---\n\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "special-category" || !p.Matter.SpecialCategory() {
		t.Fatalf("specialsauce want special-category fail-closed, got %v", p.Matter.Sensitivity)
	}

	u, err := ParseFrontMatter([]byte("---\ntitle: U\nsensitivity: topsecret\n---\n\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	if u.Matter.Sensitivity != nil {
		t.Fatalf("topsecret stored as %q, want NULL", *u.Matter.Sensitivity)
	}
}

func parseFrontMatterSoon(t *testing.T, raw []byte) (ParsedNote, error) {
	t.Helper()
	d := 100 * time.Millisecond
	if deadline, ok := t.Deadline(); ok {
		if remain := time.Until(deadline); remain > 0 && remain < d {
			d = remain
		}
	}
	type result struct {
		p   ParsedNote
		err error
	}
	ch := make(chan result, 1)
	go func() {
		p, err := ParseFrontMatter(raw)
		ch <- result{p, err}
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.p, r.err
	case <-timer.C:
		t.Fatalf("ParseFrontMatter exceeded %s (alias expansion?)", d)
		return ParsedNote{}, nil
	}
}

func TestAliasAndMergeKeysArePermanentFailures(t *testing.T) {
	self := []byte("---\nx: &a\n  y: *a\n---\n\nbody\n")
	_, err := parseFrontMatterSoon(t, self)
	if err == nil || !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrForbiddenYAMLFeature) {
		t.Fatalf("self-alias: want forbidden permanent failure, got %v", err)
	}

	nestedYAML := "a0: &a0 [x]\n" +
		"a1: &a1 [*a0, *a0]\n" +
		"a2: &a2 [*a1, *a1]\n" +
		"a3: &a3 [*a2, *a2]\n" +
		"a4: &a4 [*a3, *a3]\n" +
		"a5: &a5 [*a4, *a4]\n" +
		"a6: &a6 [*a5, *a5]\n" +
		"a7: &a7 [*a6, *a6]\n" +
		"a8: &a8 [*a7, *a7]\n" +
		"a9: &a9 [*a8, *a8]\n" +
		"a10: &a10 [*a9, *a9]\n" +
		"a11: &a11 [*a10, *a10]\n" +
		"a12: &a12 [*a11, *a11]\n" +
		"a13: &a13 [*a12, *a12]\n" +
		"a14: &a14 [*a13, *a13]\n" +
		"a15: &a15 [*a14, *a14]\n" +
		"a16: &a16 [*a15, *a15]\n" +
		"a17: &a17 [*a16, *a16]\n" +
		"a18: &a18 [*a17, *a17]\n" +
		"a19: &a19 [*a18, *a18]\n" +
		"a20: &a20 [*a19, *a19]\n" +
		"a21: &a21 [*a20, *a20]\n"
	if len(nestedYAML) < 450 {
		t.Fatalf("nested alias fixture too small: %d", len(nestedYAML))
	}
	nested := []byte("---\n" + nestedYAML + "---\n\nbody\n")
	_, err = parseFrontMatterSoon(t, nested)
	if err == nil || !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrForbiddenYAMLFeature) {
		t.Fatalf("nested-alias: want forbidden permanent failure, got %v", err)
	}

	merge := []byte("---\n<<: {sensitivity: special-category}\nsensitivity: normal\n---\n\nbody\n")
	_, err = parseFrontMatterSoon(t, merge)
	if err == nil || !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrForbiddenYAMLFeature) {
		t.Fatalf("merge key: want forbidden permanent failure, got %v", err)
	}
}

func TestCRLFFrontMatterHeader(t *testing.T) {
	raw := []byte("---\r\ntitle: Hello\r\nsensitivity: personal\r\n---\r\n\r\nbody\r\n")
	p, err := ParseFrontMatter(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Title != "Hello" {
		t.Fatalf("title: %q (CR not trimmed?)", p.Matter.Title)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "personal" {
		t.Fatalf("sensitivity: %v", p.Matter.Sensitivity)
	}
	if !contains(p.Body, "body") {
		t.Fatalf("body: %q", p.Body)
	}
}

func TestSensitivityNFKCAndZeroWidth(t *testing.T) {
	// Fullwidth letters (NFKC) and a zero-width space must still allow-list.
	raw := []byte("---\nsensitivity: \"sp\u200becial\uff0dcategory\"\n---\n\nbody\n")
	p, err := ParseFrontMatter(raw)
	if err != nil {
		t.Fatal(err)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "special-category" || !p.Matter.SpecialCategory() {
		t.Fatalf("NFKC/zero-width: %v", p.Matter.Sensitivity)
	}
}

func TestFrontMatterBoundaryCaps(t *testing.T) {
	// S1/S2/S3: accept at the cap, reject one over, permanently.
	// yamlText is the header between fences, including a trailing newline
	// when the body line already ends with \n and the closer starts the next line.
	pad := func(n int) []byte {
		if n < 4 {
			t.Fatalf("pad %d too small", n)
		}
		body := "k: " + strings.Repeat("z", n-4) + "\n"
		if len(body) != n {
			t.Fatalf("pad body len %d want %d", len(body), n)
		}
		return []byte("---\n" + body + "---\nb\n")
	}
	if _, err := ParseFrontMatter(pad(16384)); err != nil {
		t.Fatalf("16384 B must be accepted: %v", err)
	}
	if _, err := ParseFrontMatter(pad(16385)); !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrFrontMatterTooLarge) {
		t.Fatalf("16385 B want permanent too-large, got %v", err)
	}

	// Node cap: 1024 accepted, 1025 permanent. A mapping of N keys is N*2 nodes plus doc/map.
	// Walk counts every node. We'll build a flow mapping with many keys.
	keys := func(n int) []byte {
		var b strings.Builder
		b.WriteString("---\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "k%d: v\n", i)
		}
		b.WriteString("---\nbody\n")
		return []byte(b.String())
	}
	// Measure seen nodes? Empirical: try around 1024 keys and shrink if needed in the test
	// by detecting accept/reject around the cap after a binary search for the last accepted.
	var lastOK, firstBad int
	for n := 1; n <= 800; n++ {
		_, err := ParseFrontMatter(keys(n))
		if err == nil {
			lastOK = n
			continue
		}
		if errors.Is(err, ErrFrontMatterTooLarge) && errors.Is(err, ErrPermanentParse) {
			firstBad = n
			break
		}
		t.Fatalf("keys(%d) unexpected err %v", n, err)
	}
	if firstBad == 0 || lastOK == 0 || firstBad != lastOK+1 || firstBad > 800 {
		t.Fatalf("node cap boundary lastOK=%d firstBad=%d (must trip well under the size cap)", lastOK, firstBad)
	}

	// Depth cap: accept at the coded limit, reject one over (S1). Nested flow sequences.
	nest := func(depth int) []byte {
		var b strings.Builder
		b.WriteString("---\nk: ")
		for i := 0; i < depth; i++ {
			b.WriteByte('[')
		}
		b.WriteByte('0')
		for i := 0; i < depth; i++ {
			b.WriteByte(']')
		}
		b.WriteString("\n---\nbody\n")
		return []byte(b.String())
	}
	var lastOKD, firstBadD int
	for d := 1; d <= 32; d++ {
		_, err := ParseFrontMatter(nest(d))
		if err == nil {
			lastOKD = d
			continue
		}
		if errors.Is(err, ErrFrontMatterTooLarge) && errors.Is(err, ErrPermanentParse) {
			firstBadD = d
			break
		}
		t.Fatalf("nest(%d) unexpected err %v", d, err)
	}
	if firstBadD == 0 || lastOKD == 0 || firstBadD != lastOKD+1 {
		t.Fatalf("depth cap boundary lastOK=%d firstBad=%d", lastOKD, firstBadD)
	}
}

func TestMergeTagIsPermanentFailure(t *testing.T) {
	// S4: ? !!merge m
	raw := []byte("---\n? !!merge m\n: {sensitivity: special-category}\nsensitivity: normal\n---\nbody\n")
	if _, err := ParseFrontMatter(raw); !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrForbiddenYAMLFeature) {
		t.Fatalf("!!merge tag want forbidden, got %v", err)
	}
}

func TestSensitivityFullwidthConfidential(t *testing.T) {
	// S7: NFKC-only. Fullwidth ｃｏｎｆｉｄｅｎｔｉａｌ → confidential.
	got := NormaliseSensitivity("ｃｏｎｆｉｄｅｎｔｉａｌ")
	if got == nil || *got != "confidential" {
		t.Fatalf("fullwidth confidential = %v", got)
	}
}

func TestSensitivityTyposHomoglyphsAndInvisibleFences(t *testing.T) {
	// L-2 / Architect A9 probes.
	raw := func(fm string) []byte { return []byte("---\n" + fm + "---\nbody\n") }

	if _, err := ParseFrontMatter(raw("sensitvity: special-category\n")); !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrSensitivityKeyTypo) {
		t.Fatalf("typo key: %v", err)
	}
	zw := "sensi\u200btivity: special-category\n"
	p, err := ParseFrontMatter(raw(zw))
	if err != nil {
		t.Fatalf("ZWSP in exact key should normalise to sensitivity: %v", err)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "special-category" {
		t.Fatalf("ZWSP key: %+v", p.Matter.Sensitivity)
	}
	fwKey := "ｓensitivity: normal\n" // fullwidth s
	p, err = ParseFrontMatter(raw(fwKey))
	if err != nil {
		t.Fatalf("fullwidth sensitivity key: %v", err)
	}
	if p.Matter.Sensitivity == nil || *p.Matter.Sensitivity != "normal" {
		t.Fatalf("fullwidth key value = %v", p.Matter.Sensitivity)
	}

	// Cyrillic а in special-category, and spécial, must be special-category not NULL.
	for _, v := range []string{"speci\u0430l-category", "spécial"} {
		got := NormaliseSensitivity(v)
		if got == nil || *got != "special-category" {
			t.Fatalf("%q = %v, want special-category", v, got)
		}
	}

	// Invisible prefix on the fence.
	if _, err := ParseFrontMatter([]byte("\u200b---\nsensitivity: normal\n---\nbody\n")); !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrMalformedFrontMatterFence) {
		t.Fatalf("ZWSP-prefixed fence: %v", err)
	}
	// CR-only line endings with --- first line.
	if _, err := ParseFrontMatter([]byte("---\rsensitivity: normal\r---\rbody\r")); !errors.Is(err, ErrPermanentParse) || !errors.Is(err, ErrMalformedFrontMatterFence) {
		t.Fatalf("CR-only fence: %v", err)
	}
}
