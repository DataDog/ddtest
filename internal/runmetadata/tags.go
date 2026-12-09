package runmetadata

import "strings"

// CustomConfigurations reads the custom test configurations, the test.configuration.* tags, from a DD_TAGS value.
func CustomConfigurations(value string) map[string]string {
	var custom map[string]string
	for key, value := range parseTagString(value) {
		if name, ok := strings.CutPrefix(key, "test.configuration."); ok {
			if custom == nil {
				custom = map[string]string{}
			}
			custom[name] = value
		}
	}
	return custom
}

func parseTagString(str string) map[string]string {
	res := make(map[string]string)
	forEachStringTag(str, ":", func(key string, val string) {
		res[key] = val
	})
	return res
}

func forEachStringTag(str string, delimiter string, fn func(key string, val string)) {
	sep := " "
	if strings.Contains(str, ",") {
		sep = ","
	}
	for _, tag := range strings.Split(str, sep) {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		kv := strings.SplitN(tag, delimiter, 2)
		key := strings.TrimSpace(kv[0])
		if key == "" {
			continue
		}
		var val string
		if len(kv) == 2 {
			val = strings.TrimSpace(kv[1])
		}
		fn(key, val)
	}
}
