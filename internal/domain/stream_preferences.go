package domain

import (
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	MaxStreamPrefItems      = 500
	MaxStreamPrefSeriesLast = 300
	MaxStreamPrefAnimeIDs   = 300
)

// MergeStreamPreferences merges client stream preferences & cached anime IDs with stored cloud state.
// Counts merge monotonically using max(existing, incoming) plus explicit deltas;
// per-item/per-series/anime maps merge by newest updatedAt and stay capped to keep User documents compact.
func MergeStreamPreferences(existing, incoming map[string]any) map[string]any {
	movieCounts := mergeCountMap(
		toPrefMap(existing["movieCounts"]),
		toPrefMap(incoming["movieCounts"]),
		toPrefMap(incoming["movieDeltas"]),
	)
	seriesCounts := mergeCountMap(
		toPrefMap(existing["seriesCounts"]),
		toPrefMap(incoming["seriesCounts"]),
		toPrefMap(incoming["seriesDeltas"]),
	)
	itemStreams := mergeEntryMap(
		toPrefMap(existing["itemStreams"]),
		toPrefMap(incoming["itemStreams"]),
		MaxStreamPrefItems,
	)
	seriesLastStreams := mergeEntryMap(
		toPrefMap(existing["seriesLastStreams"]),
		toPrefMap(incoming["seriesLastStreams"]),
		MaxStreamPrefSeriesLast,
	)
	animeIds := mergeEntryMap(
		toPrefMap(existing["animeIds"]),
		toPrefMap(incoming["animeIds"]),
		MaxStreamPrefAnimeIDs,
	)

	return map[string]any{
		"movieCounts":       movieCounts,
		"seriesCounts":      seriesCounts,
		"itemStreams":       itemStreams,
		"seriesLastStreams": seriesLastStreams,
		"animeIds":          animeIds,
		"updatedAt":         time.Now().UnixMilli(),
	}
}

func EmptyStreamPreferences() map[string]any {
	return map[string]any{
		"movieCounts":       map[string]any{},
		"seriesCounts":      map[string]any{},
		"itemStreams":       map[string]any{},
		"seriesLastStreams": map[string]any{},
		"animeIds":          map[string]any{},
		"updatedAt":         int64(0),
	}
}

func toPrefMap(raw any) map[string]any {
	switch v := raw.(type) {
	case map[string]any:
		return v
	case bson.M:
		return map[string]any(v)
	case bson.D:
		out := make(map[string]any, len(v))
		for _, elem := range v {
			out[elem.Key] = elem.Value
		}
		return out
	default:
		return map[string]any{}
	}
}

func toPrefInt64(raw any) int64 {
	switch v := raw.(type) {
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case float32:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

func mergeCountMap(existing, incoming, deltas map[string]any) map[string]any {
	out := make(map[string]any, len(existing)+len(incoming)+len(deltas))
	for k, v := range existing {
		cleanKey := strings.ToLower(strings.TrimSpace(k))
		if cleanKey == "" {
			continue
		}
		if n := toPrefInt64(v); n > 0 {
			out[cleanKey] = n
		}
	}
	for k, v := range incoming {
		cleanKey := strings.ToLower(strings.TrimSpace(k))
		if cleanKey == "" {
			continue
		}
		inVal := toPrefInt64(v)
		curVal := toPrefInt64(out[cleanKey])
		if inVal > curVal {
			out[cleanKey] = inVal
		}
	}
	for k, v := range deltas {
		cleanKey := strings.ToLower(strings.TrimSpace(k))
		if cleanKey == "" {
			continue
		}
		delta := toPrefInt64(v)
		if delta > 0 {
			out[cleanKey] = toPrefInt64(out[cleanKey]) + delta
		}
	}
	return out
}

func mergeEntryMap(existing, incoming map[string]any, capLimit int) map[string]any {
	merged := make(map[string]map[string]any, len(existing)+len(incoming))

	apply := func(src map[string]any) {
		for k, rawVal := range src {
			key := strings.TrimSpace(k)
			if key == "" {
				continue
			}
			valMap := toPrefMap(rawVal)
			if len(valMap) == 0 {
				continue
			}
			cp := make(map[string]any, len(valMap))
			for fk, fv := range valMap {
				cp[fk] = fv
			}
			ts := toPrefInt64(cp["updatedAt"])
			if existingEntry, exists := merged[key]; exists {
				if ts < toPrefInt64(existingEntry["updatedAt"]) {
					continue
				}
			}
			merged[key] = cp
		}
	}

	apply(existing)
	apply(incoming)

	if len(merged) <= capLimit {
		out := make(map[string]any, len(merged))
		for k, v := range merged {
			out[k] = v
		}
		return out
	}

	type kv struct {
		key string
		val map[string]any
		ts  int64
	}
	items := make([]kv, 0, len(merged))
	for k, v := range merged {
		items = append(items, kv{key: k, val: v, ts: toPrefInt64(v["updatedAt"])})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ts != items[j].ts {
			return items[i].ts > items[j].ts
		}
		return items[i].key < items[j].key
	})
	out := make(map[string]any, capLimit)
	for _, itm := range items[:capLimit] {
		out[itm.key] = itm.val
	}
	return out
}
