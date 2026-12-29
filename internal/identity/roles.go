package identity

import "strings"

var tenantRoleRank = map[string]int{
	"owner":  4,
	"admin":  3,
	"member": 2,
	"viewer": 1,
}

func roleRank(role string) int {
	return tenantRoleRank[strings.ToLower(strings.TrimSpace(role))]
}

func parseGroupRoleMapWith(raw string, normalize func(string) string) map[string]string {
	result := map[string]string{}
	for _, pair := range strings.Split(raw, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		separator := strings.LastIndex(pair, "=")
		if separator <= 0 || separator == len(pair)-1 {
			continue
		}
		group := normalize(pair[:separator])
		role := strings.ToLower(strings.TrimSpace(pair[separator+1:]))
		if group == "" || role == "" {
			continue
		}
		result[group] = role
	}
	return result
}

// resolveMappedRole picks the highest-privilege role matched across groups,
// falling back to defaultRole only when no mapped group matched.
func resolveMappedRole(
	groups []string,
	roleByGroup map[string]string,
	defaultRole string,
	candidates func(string) []string,
) (string, bool) {
	best := ""
	bestRank := 0
	for _, group := range groups {
		for _, key := range candidates(group) {
			role, ok := roleByGroup[key]
			if !ok {
				continue
			}
			if rank := roleRank(role); rank > bestRank {
				best = role
				bestRank = rank
			}
		}
	}
	if best != "" {
		return best, true
	}
	if role := strings.ToLower(strings.TrimSpace(defaultRole)); role != "" {
		return role, true
	}
	return "", false
}
