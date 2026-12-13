package main

import (
	_ "embed"
	"regexp"
	"slices"
	"strings"
)

// Public metadata snapshot for the regular catalog. These hints can only
// disambiguate a *playing* alternate edition, never start an idle queue.
//
//go:embed edition_titles.tsv
var editionTitles string

type edition struct{ id, title, artists string }
type editionBook map[string][]edition

type editionRequest struct {
	digest     string
	candidates []edition
	everywhere bool
}

// Edition metadata is separate in Yandex Music, but some releases put it
// in a bracketed suffix. Do not remove words from the middle of a title.
var editionSuffix = regexp.MustCompile(`^(.+?)(?:\s*\(([^()]*)\)|\s*\[([^\[\]]*)\]|\s+[-–—]\s+(.+))$`)
var alternateVersion = regexp.MustCompile(`(?:^| )(?:8 ?bit|8 ?бит|восьмибитн(?:ая|ый)|восемь бит|чиптюн|chiptune|instrumental|инструментал(?:ьная|ьный)?|минус(?:овка)?|karaoke|караоке|live|лайв|концерт(?:ная|ный)?|акустика|акустическ(?:ая|ий)|acoustic|ремикс|remix|radio edit|radio version|радиоверсия|short(?: edit)?|короткая|сокращенная|обрезанная|snippet|сниппет|teaser|preview|фрагмент|demo|демо|clean|censored|цензурная|без мата|sped up|speed up|slowed|ускоренная|замедленная|reverb|a ?cap{1,2}ella|акапелла|без вокала|music box|piano version|lo fi|nightcore)(?: |$)`)

func editionName(song songTitle) (title string, alternate bool) {
	title = songWords(song.Title)
	alternate = alternateVersion.MatchString(songWords(song.Version))
	if part := editionSuffix.FindStringSubmatch(strings.TrimSpace(song.Title)); part != nil && alternateVersion.MatchString(songWords(part[2]+part[3]+part[4])) {
		return songWords(part[1]), true
	}
	return title, alternate
}
func credits(s songTitle) string {
	if len(s.Artists) == 0 || len(s.Artists) > 8 {
		return ""
	}
	names := make([]string, 0, len(s.Artists))
	for _, a := range s.Artists {
		name := songWords(a.Name)
		if name == "" || len(name) > 120 {
			return ""
		}
		names = append(names, name)
	}
	return strings.Join(names, "\t")
}
func (b editionBook) add(id string, s songTitle) {
	if len(s.Title) > 240 || len(s.Version) > 120 || !numericID.MatchString(id) || strings.Contains(s.Title, "*") {
		return
	}
	title, alt := editionName(s)
	v := songWords(s.Version)
	if alt || title == "" || (v != "" && v != "original" && v != "original mix" && v != "оригинал" && v != "studio version" && !strings.HasPrefix(v, "prod ") && !strings.HasPrefix(v, "feat ")) {
		return
	}
	artists := credits(s)
	if artists == "" {
		return
	}
	b[title] = append(b[title], edition{id, title, artists})
}

var regularEditions = func() editionBook {
	book := editionBook{}
	for _, line := range strings.Split(strings.TrimSpace(editionTitles), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			panic("invalid edition metadata")
		}
		s := songTitle{Title: f[1], Version: f[2]}
		for _, name := range f[3:] {
			s.Artists = append(s.Artists, struct{ Name string }{name})
		}
		book.add(f[0], s)
	}
	return book
}()

func titleQuery(text string) string {
	verb, query, ok := strings.Cut(strings.TrimPrefix(songWords(text), "алиса "), " ")
	if !ok || (verb != "включи" && verb != "поставь" && verb != "сыграй" && verb != "запусти" && verb != "включай") {
		return ""
	}
	query = strings.TrimSuffix(query, " пожалуйста")
	if rest, ok := strings.CutPrefix(query, "везде "); ok {
		query = rest + " везде"
	}
	for _, prefix := range []string{"полную версию ", "оригинальную версию ", "обычную версию ", "нормальную версию ", "оригинал ", "полную песню ", "песню группы ", "песню ", "трек ", "композицию ", "группу ", "исполнителя "} {
		if rest, ok := strings.CutPrefix(query, prefix); ok {
			query = rest
			break
		}
	}
	for _, suffix := range []string{" полностью", " без цензуры", " полная версия", " оригинал", " обычная версия"} {
		if rest, ok := strings.CutSuffix(query, suffix); ok {
			query = rest
			break
		}
	}
	return query
}

// Only the edges of an exact title can contain an artist or a filler.
// A title without an artist needs the current player's confirmed credits.
func (idx recoveryIndex) preferred(text, digest string) *editionRequest {
	query := titleQuery(text)
	everywhere := strings.HasSuffix(query, " везде") || strings.HasPrefix(query, "везде ")
	query = strings.TrimPrefix(strings.TrimSuffix(query, " везде"), "везде ")
	if query == "" || len(query) > 512 {
		return nil
	}
	r := &editionRequest{digest: digest, everywhere: everywhere}
	lookup := func(title, artist string) {
		for _, book := range []editionBook{idx.originals, regularEditions} {
			for _, e := range book[title] {
				if artist != "" && !slices.Contains(strings.Split(e.artists, "\t"), artist) && artist != strings.ReplaceAll(e.artists, "\t", " и ") {
					continue
				}
				if !slices.Contains(r.candidates, e) {
					r.candidates = append(r.candidates, e)
				}
			}
		}
	}
	consider := func(title, artist string) {
		lookup(title, artist)
		// Accusative in a play request (e.g. "Подругу"). This is only a
		// hint: both independent catalog titles still have to match exactly.
		if stem, ok := strings.CutSuffix(title, "у"); ok {
			lookup(stem+"а", artist)
		}
		if stem, ok := strings.CutSuffix(title, "ю"); ok {
			lookup(stem+"я", artist)
		}
	}
	consider(query, "")
	for i, c := range query {
		if c != ' ' {
			continue
		}
		left, right := query[:i], query[i+1:]
		consider(right, left)
		consider(left, right)
		for _, word := range []string{"песня ", "песню ", "трек ", "композиция "} {
			if title, ok := strings.CutPrefix(right, word); ok {
				consider(title, left)
			}
		}
		for _, word := range []string{"от ", "группы ", "исполнителя "} {
			if artist, ok := strings.CutPrefix(right, word); ok {
				consider(left, artist)
			}
		}
	}
	if len(r.candidates) == 0 {
		return nil
	}
	return r
}
func (r *editionRequest) choose(selected string, s songTitle, index trackIndex) (edition, bool) {
	title, alt := editionName(s)
	if !alt || title == "" {
		return edition{}, false
	}
	actual := credits(s)
	var best edition
	for _, e := range r.candidates {
		if e.title != title || e.artists != actual || e.id == selected {
			continue
		}
		_, inPrimary := index[e.id]
		_, extra := unavailableTitles[e.id]
		if !inPrimary && !extra {
			continue
		}
		// Duplicated album/single IDs with identical title and credits:
		// prefer a regular catalog release, then a stable ID.
		_, primaryBest := index[best.id]
		if best.id == "" || inPrimary && !primaryBest || inPrimary == primaryBest && e.id < best.id {
			best = e
		}
	}
	return best, best.id != ""
}

func (b editionBook) contains(e edition) bool { return slices.Contains(b[e.title], e) }
