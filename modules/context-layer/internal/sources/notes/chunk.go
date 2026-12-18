package notes

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxChunks is the per-file cap (vector-layer §7.2).
const MaxChunks = 64

// MaxChunkTokens is the soft ceiling per chunk (~1,600 characters).
const MaxChunkTokens = 400

// charsPerToken is the estimate used for tokens_est.
const charsPerToken = 4

// Chunk is one heading-scoped slice of a note, ready to embed.
type Chunk struct {
	Ordinal    int
	Heading    string
	Content    string // includes the contextual header
	Body       string // the paragraph body only, for hashing stability
	ContentSHA string
	TokensEst  int
}

// ChunkNote splits body on H2/H3, then on paragraphs to ≤ 400 tokens with
// one paragraph of overlap. Each chunk is prefixed with `title > heading`
// and the front-matter summary. At most MaxChunks are returned.
func ChunkNote(title, summary, body string) []Chunk {
	sections := splitHeadings(body)
	var out []Chunk
	for _, sec := range sections {
		header := contextualHeader(title, sec.heading, summary)
		paras := splitParagraphs(sec.body)
		groups := packParagraphs(paras, header, MaxChunkTokens)
		for _, g := range groups {
			if len(out) >= MaxChunks {
				return out
			}
			content := header + g.text
			sha := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
			out = append(out, Chunk{
				Ordinal:    len(out),
				Heading:    sec.heading,
				Content:    content,
				Body:       g.text,
				ContentSHA: sha,
				TokensEst:  tokensEst(content),
			})
		}
	}
	if len(out) == 0 && strings.TrimSpace(body) == "" && title == "" && summary == "" {
		return nil
	}
	if len(out) == 0 {
		header := contextualHeader(title, "", summary)
		content := header + strings.TrimSpace(body)
		sha := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
		out = append(out, Chunk{
			Content: content, ContentSHA: sha, TokensEst: tokensEst(content),
		})
	}
	return out
}

type section struct {
	heading, body string
}

func splitHeadings(body string) []section {
	lines := strings.Split(body, "\n")
	var out []section
	cur := section{}
	started := false
	flush := func() {
		if !started && cur.heading == "" && strings.TrimSpace(cur.body) == "" {
			return
		}
		out = append(out, cur)
	}
	for _, line := range lines {
		if isH2H3(line) {
			if started || cur.heading != "" || strings.TrimSpace(cur.body) != "" {
				flush()
			}
			cur = section{heading: strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))}
			started = true
			continue
		}
		if cur.body != "" {
			cur.body += "\n"
		}
		cur.body += line
		started = true
	}
	flush()
	if len(out) == 0 {
		return []section{{body: body}}
	}
	return out
}

func isH2H3(line string) bool {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "### ") {
		return true
	}
	if strings.HasPrefix(s, "## ") && !strings.HasPrefix(s, "####") {
		return true
	}
	return false
}

func splitParagraphs(body string) []string {
	parts := strings.Split(body, "\n\n")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 && strings.TrimSpace(body) != "" {
		return []string{strings.TrimSpace(body)}
	}
	return out
}

type packed struct{ text string }

func packParagraphs(paras []string, header string, maxTok int) []packed {
	if len(paras) == 0 {
		if strings.TrimSpace(header) == "" {
			return nil
		}
		return []packed{{text: ""}}
	}
	headerTok := tokensEst(header)
	budget := maxTok - headerTok
	if budget < 32 {
		budget = 32
	}
	var out []packed
	var cur []string
	curTok := 0
	flush := func(overlap string) {
		if len(cur) == 0 {
			return
		}
		out = append(out, packed{text: strings.Join(cur, "\n\n")})
		if overlap != "" {
			cur = []string{overlap}
			curTok = tokensEst(overlap)
		} else {
			cur = nil
			curTok = 0
		}
	}
	for _, p := range paras {
		pt := tokensEst(p)
		if len(cur) > 0 && curTok+pt > budget {
			// one paragraph of overlap with the next group
			prev := cur[len(cur)-1]
			flush(prev)
			if curTok+pt > budget && len(cur) == 1 {
				// the overlap paragraph alone plus p is still over budget:
				// start a new group with just p (no forced overlap).
				cur = []string{p}
				curTok = pt
				continue
			}
		}
		cur = append(cur, p)
		curTok += pt
	}
	flush("")
	return out
}

func contextualHeader(title, heading, summary string) string {
	var b strings.Builder
	t := strings.TrimSpace(title)
	h := strings.TrimSpace(heading)
	switch {
	case t != "" && h != "":
		b.WriteString(t)
		b.WriteString(" > ")
		b.WriteString(h)
	case t != "":
		b.WriteString(t)
	case h != "":
		b.WriteString(h)
	}
	if s := strings.TrimSpace(summary); s != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s)
	}
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	return b.String()
}

func tokensEst(s string) int {
	n := utf8.RuneCountInString(s)
	if n == 0 {
		return 0
	}
	return (n + charsPerToken - 1) / charsPerToken
}
