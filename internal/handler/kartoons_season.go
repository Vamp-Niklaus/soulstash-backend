package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"soulstash/internal/platform/kartoons"
)

// Kartoons merge for series detail and season endpoints.
//
// Series match: normalized titles must be equal, ignoring repeated letters (Hadi = Haddi). Text in parentheses counts
// as an alternate title ("Pakdam Pakdai (Rat-A-Tat)" matches "Pakdam Pakdai" and
// "Rat-A-Tat"). Years are compared only when both sides have one, and may differ by 1. Posters are ignored.
//
// Series detail: the title comes from Kartoons when matched. Seasons are the union of
// TMDB seasons and Kartoons seasons; a season that exists only on Kartoons is added.
//
// Season episodes: the source with more episodes that season is the priority, ties go
// to TMDB. Same number and same title become one entry (fields from priority, empty
// ones filled from the other). Same number, different title stay as separate entries.
// Ids are SxEy-tmdb, SxEy-kartoon, or SxEy-<priority>. Episode numbers are never decimal.

var ksHTTP = &http.Client{Timeout: 10 * time.Second}

var (
	ksNonAlnum     = regexp.MustCompile(`[^a-z0-9]+`)
	ksStopwords    = regexp.MustCompile(`\b(the|a|an)\b`)
	ksParen        = regexp.MustCompile(`\(([^)]*)\)`)
	ksSxxExxSuffix = regexp.MustCompile(`(?i)\s*S\d+E\d+.*$`)
	ksSeasonSuffix = regexp.MustCompile(`(?i)\s*Season\s*\d+.*$`)
)

// seriesSeasonWithKartoons serves GET /series/{id}/season/{seasonNumber}.
// Works for seasons TMDB has and for seasons only Kartoons has.
func (h *ContentHandler) seriesSeasonWithKartoons(w http.ResponseWriter, r *http.Request, id, season string) {
	seasonNumber, err := strconv.Atoi(season)
	if err != nil || seasonNumber <= 0 {
		h.fetchProxy(w, r, fmt.Sprintf("/3/tv/%s/season/%s", id, season))
		return
	}

	ctx := r.Context()
	var tmdbEps []map[string]any
	data, tmdbErr := h.tmdbClient.Get(ctx, fmt.Sprintf("/3/tv/%s/season/%d", id, seasonNumber), requestQueryParams(r))
	if tmdbErr != nil || data == nil {
		data = map[string]any{"season_number": seasonNumber, "name": fmt.Sprintf("Season %d", seasonNumber)}
	} else {
		rawEps, _ := data["episodes"].([]any)
		tmdbEps = ksMaps(rawEps)
	}

	q := r.URL.Query()
	year := ksYear(q.Get("year"))
	names := []string{strings.TrimSpace(q.Get("title"))}
	if tv, tvErr := h.tmdbClient.Get(ctx, "/3/tv/"+id, map[string]string{}); tvErr == nil {
		names = append(names, ksString(tv["name"]), ksString(tv["original_name"]))
		if year == 0 {
			year = ksYear(ksString(tv["first_air_date"]))
		}
	}

	merged := ksMergeSeason(ctx, tmdbEps, names, year, seasonNumber)
	if tmdbErr != nil && len(merged) == 0 {
		writeError(w, http.StatusNotFound, "Season not found")
		return
	}

	episodes := make([]any, 0, len(merged))
	for _, ep := range merged {
		episodes = append(episodes, ep)
	}
	data["episodes"] = episodes
	writeJSON(w, http.StatusOK, data)
}

// ksMergeSeriesDetail updates a TMDB series detail in place with the Kartoons title and seasons.
// It does nothing when no Kartoons show matches.
func ksMergeSeriesDetail(ctx context.Context, data map[string]any) {
	names := []string{ksString(data["name"]), ksString(data["original_name"])}
	year := ksYear(ksString(data["first_air_date"]))

	show, ok := ksFindShow(ctx, names, year)
	if !ok {
		return
	}
	slug := ksString(show["slug"])

	if title := strings.TrimSpace(ksString(show["title"])); title != "" {
		data["name"] = title
	}
	data["kartoons_slug"] = slug
	data["kartoons_id"] = ksString(show["_id"])

	kSeasons := ksShowSeasons(ctx, slug)
	if len(kSeasons) == 0 {
		return
	}

	rawSeasons, _ := data["seasons"].([]any)
	seasons := ksMaps(rawSeasons)
	byNum := map[int]int{}
	for i, s := range seasons {
		byNum[int(ksNumber(s["season_number"]))] = i
	}

	for _, ks := range kSeasons {
		n := int(ksNumber(ks["seasonNumber"]))
		if n < 0 {
			continue
		}
		kCount := int(ksNumber(ks["episodeCount"]))
		if idx, exists := byNum[n]; exists {
			if kCount > int(ksNumber(seasons[idx]["episode_count"])) {
				seasons[idx]["episode_count"] = kCount
			}
			continue
		}
		seasons = append(seasons, map[string]any{
			"id":            fmt.Sprintf("kartoons-%s-s%d", slug, n),
			"season_number": n,
			"name":          fmt.Sprintf("Season %d", n),
			"overview":      "",
			"air_date":      nil,
			"poster_path":   ksTMDBPath(ksFirstNonEmpty(ks["image"], show["image"])),
			"episode_count": kCount,
			"source":        "kartoon",
		})
		byNum[n] = len(seasons) - 1
	}

	sort.SliceStable(seasons, func(i, j int) bool {
		return ksNumber(seasons[i]["season_number"]) < ksNumber(seasons[j]["season_number"])
	})

	out := make([]any, 0, len(seasons))
	for _, s := range seasons {
		out = append(out, s)
	}
	data["seasons"] = out
	data["number_of_seasons"] = len(seasons)
}

// ksMergeSeason returns the TMDB episodes unioned with the Kartoons episodes for one season.
// If no show matches or Kartoons has no episodes for the season, the input is returned unchanged.
func ksMergeSeason(ctx context.Context, tmdbEps []map[string]any, names []string, year, seasonNumber int) []map[string]any {
	show, ok := ksFindShow(ctx, names, year)
	if !ok {
		return tmdbEps
	}
	slug := ksString(show["slug"])

	kEps := ksSeasonEpisodes(ctx, slug, seasonNumber)
	if len(kEps) == 0 {
		return tmdbEps
	}
	return ksUnionEpisodes(tmdbEps, kEps, slug, seasonNumber)
}

// ksFindShow searches Kartoons by each title and returns the first show that matches.
func ksFindShow(ctx context.Context, names []string, year int) (map[string]any, bool) {
	seenTerm := map[string]bool{}
	var terms []string
	for _, n := range names {
		c := ksCleanTitle(n)
		if c == "" || seenTerm[c] {
			continue
		}
		seenTerm[c] = true
		terms = append(terms, c)
	}

	seenSlug := map[string]bool{}
	for _, term := range terms {
		payload, ok := ksGet(ctx, "https://api.kartoons.me/api/shows?search="+url.QueryEscape(term))
		if !ok {
			continue
		}
		for _, c := range ksItems(payload, "data") {
			slug := ksString(c["slug"])
			if slug == "" || seenSlug[slug] {
				continue
			}
			seenSlug[slug] = true
			if ksShowMatches(c, names, year) {
					slog.Info("[Kartoons] matched Kartoons show", slog.String("slug", slug), slog.Any("names", names), slog.Int("year", year))
				return c, true
			}
		}
	}
	slog.Warn("[Kartoons] no matching Kartoons show for TMDB title",
		slog.Any("names", names), slog.Int("year", year), slog.Any("searchTerms", terms))

	return nil, false
}

func ksShowMatches(c map[string]any, names []string, year int) bool {
	kYear := ksYear(ksFirstNonEmpty(c["startYear"], c["releaseYear"]))
	if year != 0 && kYear != 0 && (year-kYear > 1 || kYear-year > 1) {
		return false
	}
	kTitles := ksTitleVariants(ksString(c["title"]))
	for _, n := range names {
		nn := ksNormalize(n)
		if nn == "" {
			continue
		}
		for _, kt := range kTitles {
			if kt != "" && (kt == nn || (len(nn) >= 6 && ksLoose(kt) == ksLoose(nn))) {
				return true
			}
		}
	}
	return false
}

// ksLoose collapses repeated letters ("haddi mera buddy" -> "hadi mera budy") so a doubled
// letter in one spelling (Hadi/Haddi) does not stop an otherwise identical title from matching.
func ksLoose(s string) string {
	var b strings.Builder
	var prev rune
	for _, r := range s {
		if r == prev && r >= 'a' && r <= 'z' {
			continue
		}
		b.WriteRune(r)
		prev = r
	}
	return b.String()
}


// ksTitleVariants returns the full title, the title without parentheses, and the text inside them.
func ksTitleVariants(title string) []string {
	out := []string{ksNormalize(title)}
	if m := ksParen.FindStringSubmatch(title); m != nil {
		out = append(out, ksNormalize(m[1]))
		out = append(out, ksNormalize(ksParen.ReplaceAllString(title, "")))
	}
	return out
}

// ksUnionEpisodes merges TMDB and Kartoons episodes for one season.
func ksUnionEpisodes(tmdbEps []map[string]any, kEps []map[string]any, slug string, seasonNumber int) []map[string]any {
	tByNum := map[int]map[string]any{}
	for _, t := range tmdbEps {
		n := int(ksNumber(t["episode_number"]))
		if n <= 0 {
			continue
		}
		if _, exists := tByNum[n]; !exists {
			tByNum[n] = t
		}
	}

	kByNum := map[int]map[string]any{}
	var kNoNumber []map[string]any
	for _, k := range kEps {
		n := int(ksNumber(k["episodeNumber"]))
		if n <= 0 {
			kNoNumber = append(kNoNumber, k)
			continue
		}
		if _, exists := kByNum[n]; !exists {
			kByNum[n] = k
		}
	}

	tmdbPriority := len(tmdbEps) >= len(kEps)

	nums := map[int]bool{}
	for n := range tByNum {
		nums[n] = true
	}
	for n := range kByNum {
		nums[n] = true
	}
	sorted := make([]int, 0, len(nums))
	for n := range nums {
		sorted = append(sorted, n)
	}
	sort.Ints(sorted)

	out := make([]map[string]any, 0, len(sorted)+len(kNoNumber))
	for _, n := range sorted {
		t, hasT := tByNum[n]
		k, hasK := kByNum[n]

		switch {
		case hasT && hasK:
			tTitle := ksNormalize(ksString(t["name"]))
			kTitle := ksNormalize(ksString(k["title"]))
			if tTitle != "" && tTitle == kTitle {
				out = append(out, ksBuildMerged(t, k, tmdbPriority, slug, seasonNumber, n))
			} else if tmdbPriority {
				out = append(out, ksBuildTmdb(t, seasonNumber, n), ksBuildKartoon(k, slug, seasonNumber, n))
			} else {
				out = append(out, ksBuildKartoon(k, slug, seasonNumber, n), ksBuildTmdb(t, seasonNumber, n))
			}
		case hasT:
			out = append(out, ksBuildTmdb(t, seasonNumber, n))
		default:
			out = append(out, ksBuildKartoon(k, slug, seasonNumber, n))
		}
	}

	// Kartoons episodes without a number are kept at the end, without a number.
	for i, k := range kNoNumber {
		entry := ksBuildKartoon(k, slug, seasonNumber, 0)
		entry["id"] = fmt.Sprintf("S%d-kartoon-x%d", seasonNumber, i+1)
		entry["episode_number"] = nil
		out = append(out, entry)
	}

	return out
}

func ksBuildTmdb(t map[string]any, seasonNumber, n int) map[string]any {
	entry := make(map[string]any, len(t)+6)
	for k, v := range t {
		entry[k] = v
	}
	entry["tmdb_episode_id"] = t["id"]
	entry["id"] = fmt.Sprintf("S%dE%d-tmdb", seasonNumber, n)
	entry["episode_number"] = n
	entry["season_number"] = seasonNumber
	entry["source"] = "tmdb"
	entry["has_kartoons"] = false
	return entry
}

func ksBuildKartoon(k map[string]any, slug string, seasonNumber, n int) map[string]any {
	title := ksString(k["title"])
	name := title
	if name == "" {
		name = fmt.Sprintf("Episode %d", n)
	}
	return map[string]any{
		"id":                  fmt.Sprintf("S%dE%d-kartoon", seasonNumber, n),
		"episode_number":      n,
		"season_number":       seasonNumber,
		"name":                name,
		"overview":            ksString(k["description"]),
		"still_path":          ksFirstNonEmpty(k["thumbnail"], k["image"]),
		"air_date":            ksString(k["airDate"]),
		"runtime":             nil,
		"vote_average":        ksNumber(k["rating"]),
		"source":              "kartoon",
		"has_kartoons":        true,
		"kartoons_episode_id": ksString(k["_id"]),
		"kartoons_slug":       slug,
		"kartoons_title":      title,
	}
}

// ksBuildMerged keeps the priority source's fields and fills empty ones from the other source.
func ksBuildMerged(t, k map[string]any, tmdbPriority bool, slug string, seasonNumber, n int) map[string]any {
	tEntry := ksBuildTmdb(t, seasonNumber, n)
	kEntry := ksBuildKartoon(k, slug, seasonNumber, n)

	for _, field := range []string{"name", "overview", "still_path", "air_date", "runtime", "vote_average"} {
		tv, kv := tEntry[field], kEntry[field]
		if tmdbPriority {
			if ksIsEmpty(tv) {
				tEntry[field] = kv
			}
		} else if !ksIsEmpty(kv) {
			tEntry[field] = kv
		}
	}

	priority := "kartoon"
	if tmdbPriority {
		priority = "tmdb"
	}
	tEntry["id"] = fmt.Sprintf("S%dE%d-%s", seasonNumber, n, priority)
	tEntry["source"] = "merged"
	tEntry["priority_source"] = priority
	tEntry["has_kartoons"] = true
	tEntry["kartoons_episode_id"] = kEntry["kartoons_episode_id"]
	tEntry["kartoons_slug"] = slug
	tEntry["kartoons_title"] = kEntry["kartoons_title"]
	return tEntry
}

// ksShowSeasons returns the season list of a Kartoons show.
func ksShowSeasons(ctx context.Context, slug string) []map[string]any {
	detail, ok := ksGet(ctx, "https://api.kartoons.me/api/shows/"+url.PathEscape(slug))
	if !ok {
		return nil
	}
	obj, _ := detail.(map[string]any)
	if inner, ok := obj["data"].(map[string]any); ok {
		obj = inner
	}
	return ksItems(obj["seasons"])
}

func ksSeasonEpisodes(ctx context.Context, slug string, seasonNumber int) []map[string]any {
	payload, ok := ksGet(ctx, fmt.Sprintf("https://api.kartoons.me/api/shows/%s/season/season-%d/all-episodes", url.PathEscape(slug), seasonNumber))
	if !ok {
		return nil
	}
	return ksItems(payload, "data", "episodes")
}

// ksTMDBPath converts a full TMDB image URL to the path form TMDB uses (/abc.jpg).
func ksTMDBPath(v string) string {
	if i := strings.Index(v, "image.tmdb.org/t/p/"); i >= 0 {
		rest := v[i+len("image.tmdb.org/t/p/"):]
		if slash := strings.Index(rest, "/"); slash >= 0 {
			return rest[slash:]
		}
	}
	return v
}

// ksNormalize lowercases, folds punctuation and "&", and drops articles.
// ASCII-only: accented letters are removed rather than transliterated.
func ksNormalize(s string) string {
	v := strings.ToLower(s)
	v = strings.ReplaceAll(v, "&", " and ")
	v = ksNonAlnum.ReplaceAllString(v, " ")
	v = ksStopwords.ReplaceAllString(v, " ")
	return strings.Join(strings.Fields(v), " ")
}

// ksCleanTitle strips episode and season suffixes from a series title.
func ksCleanTitle(title string) string {
	v := ksSxxExxSuffix.ReplaceAllString(title, "")
	v = ksSeasonSuffix.ReplaceAllString(v, "")
	return strings.Join(strings.Fields(v), " ")
}

func ksGet(ctx context.Context, rawURL string) (any, bool) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")

	resp, err := kartoons.Default.Do(ksHTTP, req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, false
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, false
	}
	return v, true
}

// ksItems accepts either a bare array or an object holding an array under one of keys.
func ksItems(payload any, keys ...string) []map[string]any {
	if arr, ok := payload.([]any); ok {
		return ksMaps(arr)
	}
	obj, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	for _, k := range keys {
		if arr, ok := obj[k].([]any); ok {
			return ksMaps(arr)
		}
	}
	return nil
}

func ksMaps(arr []any) []map[string]any {
	out := make([]map[string]any, 0, len(arr))
	for _, v := range arr {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// ksString mirrors JavaScript String() for the JSON values these APIs return.
func ksString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

// ksNumber mirrors JavaScript Number() with 0 for missing or non-numeric values.
func ksNumber(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0
		}
		return n
	default:
		return 0
	}
}

func ksYear(s string) int {
	if len(s) >= 4 {
		if n, err := strconv.Atoi(s[:4]); err == nil {
			return n
		}
	}
	return 0
}

func ksIsEmpty(v any) bool {
	return v == nil || ksString(v) == ""
}

func ksFirstNonEmpty(vals ...any) string {
	for _, v := range vals {
		if s := ksString(v); s != "" {
			return s
		}
	}
	return ""
}
