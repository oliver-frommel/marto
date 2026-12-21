package ramdisk

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// SelectRootDevice evaluates Metal3/Ironic root_device hints against discovered disks
// and returns the chosen target disk (smallest matching disk, matching IPA semantics).
func SelectRootDevice(disks []Disk, hints map[string]any) (Disk, error) {
	if len(disks) == 0 {
		return Disk{}, fmt.Errorf("no block devices found on host")
	}

	candidates := make([]Disk, 0, len(disks))
	for _, d := range disks {
		if matchesHints(d, hints) {
			candidates = append(candidates, d)
		}
	}
	if len(candidates) == 0 {
		return Disk{}, fmt.Errorf("no block device matched root_device_hints %v", hints)
	}

	// Deterministic IPA ordering: smallest matching disk first, then lexicographical name.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Size != candidates[j].Size {
			return candidates[i].Size < candidates[j].Size
		}
		return candidates[i].Name < candidates[j].Name
	})
	return candidates[0], nil
}

func matchesHints(d Disk, hints map[string]any) bool {
	if len(hints) == 0 {
		return true
	}
	for k, want := range hints {
		switch k {
		case "name", "device_name":
			if !matchStringHint(d.Name, want) {
				return false
			}
		case "model":
			if !matchStringHint(d.Model, want) {
				return false
			}
		case "vendor":
			if !matchStringHint(d.Vendor, want) {
				return false
			}
		case "serial":
			if !matchStringHint(d.Serial, want) {
				return false
			}
		case "wwn", "wwn_with_extension":
			if !matchStringHint(d.WWN, want) {
				return false
			}
		case "hctl":
			if !matchStringHint(d.HCTL, want) {
				return false
			}
		case "by_path":
			if !matchStringHint(d.ByPath, want) {
				return false
			}
		case "rotational":
			wantBool, ok := parseBoolHint(want)
			if !ok || d.Rotational != wantBool {
				return false
			}
		case "size":
			sizeGB := d.Size / (1024 * 1024 * 1024)
			if !matchSizeHint(sizeGB, want) {
				return false
			}
		}
	}
	return true
}

func matchStringHint(actual string, want any) bool {
	s := strings.TrimSpace(fmt.Sprintf("%v", want))
	if s == "" {
		return true
	}
	// Support Ironic Oslo "<or> a b" operator
	if strings.HasPrefix(s, "<or>") {
		for _, opt := range strings.Fields(strings.TrimPrefix(s, "<or>")) {
			if strings.EqualFold(strings.TrimSpace(actual), opt) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(s, "<in>") {
		sub := strings.TrimSpace(strings.TrimPrefix(s, "<in>"))
		return strings.Contains(strings.ToLower(actual), strings.ToLower(sub))
	}
	return strings.EqualFold(strings.TrimSpace(actual), s)
}

func parseBoolHint(want any) (bool, bool) {
	switch v := want.(type) {
	case bool:
		return v, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		return b, err == nil
	default:
		return false, false
	}
}

func matchSizeHint(actualGB int64, want any) bool {
	switch v := want.(type) {
	case int:
		return actualGB == int64(v)
	case int64:
		return actualGB == v
	case float64:
		return actualGB == int64(v)
	case string:
		expr := strings.TrimSpace(v)
		switch {
		case strings.HasPrefix(expr, ">="):
			n, err := strconv.ParseInt(strings.TrimSpace(expr[2:]), 10, 64)
			return err == nil && actualGB >= n
		case strings.HasPrefix(expr, "<="):
			n, err := strconv.ParseInt(strings.TrimSpace(expr[2:]), 10, 64)
			return err == nil && actualGB <= n
		case strings.HasPrefix(expr, "=="):
			n, err := strconv.ParseInt(strings.TrimSpace(expr[2:]), 10, 64)
			return err == nil && actualGB == n
		case strings.HasPrefix(expr, ">"):
			n, err := strconv.ParseInt(strings.TrimSpace(expr[1:]), 10, 64)
			return err == nil && actualGB > n
		case strings.HasPrefix(expr, "<"):
			n, err := strconv.ParseInt(strings.TrimSpace(expr[1:]), 10, 64)
			return err == nil && actualGB < n
		default:
			n, err := strconv.ParseInt(expr, 10, 64)
			return err == nil && actualGB == n
		}
	default:
		return false
	}
}
