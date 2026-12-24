package core

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Modal sandbox tags that modalbox sets on every sandbox it creates where the
// platform allows tags (V1 and V2 sandboxes; not persistent sx- sandboxes, for
// which only Modal Go SDK v0.12.1 and later accept them, and only at create).
const (
	// TagMarker marks a sandbox as created by modalbox. `modalbox reap`
	// lists sandboxes by this tag.
	TagMarker      = "modalbox"
	TagMarkerValue = "1"
	// TagBox holds the modalbox box name. `modalbox cost` groups by it.
	TagBox = "modalbox_box"
	// TagHost holds the hostname of the machine that created the sandbox, so
	// `modalbox reap` can tell another machine's boxes from real orphans.
	TagHost = "modalbox_host"
	// TagCreated holds the sandbox creation time in Unix seconds, because the
	// SDK's Sandboxes.List does not expose creation time.
	TagCreated = "modalbox_created"
	// TagGPU holds the requested GPU spec or preference list ("L4,A10G").
	TagGPU = "modalbox_gpu"
	// TagProfile holds the box profile (dev, lite, gpu).
	TagProfile = "modalbox_profile"
)

// Tags that `modalbox run`, `fork` and `recipe prepare` add through
// CreateOpts.Tags. They do not count towards MaxUserTags, so that a box with
// the maximum can still be forked.
const (
	// TagRun holds the id of the `run` or `fork` that created a sandbox.
	TagRun = "modalbox_run"
	// TagRecipe holds the recipe a sandbox was created from.
	TagRecipe = "modalbox_recipe"
)

// MaxUserTags caps the number of caller-supplied tags on one box.
const MaxUserTags = 16

const maxTagValueLen = 256

// SystemTagKeys returns the tag keys modalbox manages itself. Callers cannot
// set these through CreateOpts.Tags.
func SystemTagKeys() []string {
	return []string{TagMarker, TagBox, TagHost, TagCreated, TagGPU, TagProfile}
}

func isSystemTagKey(key string) bool {
	for _, k := range SystemTagKeys() {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

var tagKeyRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// NormalizeUserTags validates caller-supplied tags: keys must match
// ^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$ and must not be one of SystemTagKeys;
// values must be at most 256 characters without control characters. Keys and
// values are trimmed. Returns nil for an empty map.
func NormalizeUserTags(tags map[string]string) (map[string]string, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(tags))
	for rawKey, rawVal := range tags {
		key := strings.TrimSpace(rawKey)
		val := strings.TrimSpace(rawVal)
		if !tagKeyRegexp.MatchString(key) {
			return nil, fmt.Errorf("%w: tag key %q must match ^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$", types.ErrInvalidConfig, rawKey)
		}
		if isSystemTagKey(key) {
			return nil, fmt.Errorf("%w: tag key %q is reserved for modalbox (reserved: %s)", types.ErrInvalidConfig, key, strings.Join(SystemTagKeys(), ", "))
		}
		if len(val) > maxTagValueLen {
			return nil, fmt.Errorf("%w: value of tag %q is longer than %d characters", types.ErrInvalidConfig, key, maxTagValueLen)
		}
		for _, r := range val {
			if unicode.IsControl(r) {
				return nil, fmt.Errorf("%w: value of tag %q must not contain control characters", types.ErrInvalidConfig, key)
			}
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%w: duplicate tag key %q", types.ErrInvalidConfig, key)
		}
		out[key] = val
	}
	count := len(out)
	for _, key := range []string{TagRun, TagRecipe} {
		if _, ok := out[key]; ok {
			count--
		}
	}
	if count > MaxUserTags {
		return nil, fmt.Errorf("%w: %d tags given (at most %d)", types.ErrInvalidConfig, count, MaxUserTags)
	}
	return out, nil
}

// ParseTagAssignments parses KEY=VALUE strings (as given to repeated --tag or
// --filter flags) into a map. An empty value ("KEY=") is allowed; a missing
// "=" is not.
func ParseTagAssignments(items []string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(items))
	for _, item := range items {
		idx := strings.IndexByte(item, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("%w: tag %q must use KEY=VALUE", types.ErrInvalidConfig, item)
		}
		key := strings.TrimSpace(item[:idx])
		if key == "" {
			return nil, fmt.Errorf("%w: tag %q must use KEY=VALUE", types.ErrInvalidConfig, item)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%w: tag key %q given twice", types.ErrInvalidConfig, key)
		}
		out[key] = strings.TrimSpace(item[idx+1:])
	}
	return out, nil
}

// FormatTags renders tags as "k1=v1, k2=v2" sorted by key, or "" when empty.
func FormatTags(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+tags[k])
	}
	return strings.Join(parts, ", ")
}

var (
	hostTagOnce  sync.Once
	hostTagValue string
)

// LocalHostTag returns the value modalbox writes into TagHost for sandboxes
// created on this machine: the lower-cased short hostname, or "unknown".
func LocalHostTag() string {
	hostTagOnce.Do(func() {
		hostTagValue = sanitizeHostTag(hostnameFunc())
	})
	return hostTagValue
}

var hostnameFunc = func() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

func sanitizeHostTag(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexByte(h, '.'); idx > 0 {
		h = h[:idx]
	}
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "unknown"
	}
	return out
}

// buildSandboxTags merges the caller's tags with modalbox's system tags for a
// sandbox being created now. System tags win over caller tags with the same
// key (NormalizeUserTags already rejects those).
func buildSandboxTags(boxName string, profile types.ProfileName, gpu string, userTags map[string]string, now time.Time) map[string]string {
	tags := make(map[string]string, len(userTags)+6)
	for k, v := range userTags {
		tags[k] = v
	}
	tags[TagMarker] = TagMarkerValue
	if boxName != "" {
		tags[TagBox] = boxName
	}
	tags[TagHost] = LocalHostTag()
	tags[TagCreated] = strconv.FormatInt(now.UTC().Unix(), 10)
	if profile != "" {
		tags[TagProfile] = string(profile)
	}
	if strings.TrimSpace(gpu) != "" {
		tags[TagGPU] = gpu
	}
	return tags
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
