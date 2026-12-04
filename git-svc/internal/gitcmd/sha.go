package gitcmd

// IsFullSHA reports whether s is a full SHA-1 object ID in lowercase hex, as
// git prints it. git-svc creates every repository with SHA-1 (ADR 0013).
func IsFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
