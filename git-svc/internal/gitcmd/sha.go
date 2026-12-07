package gitcmd

// ZeroSHA is the SHA-1 object ID that means "no object", as in git's hooks:
// a ref update from ZeroSHA creates the ref, and one to ZeroSHA deletes it.
const ZeroSHA = "0000000000000000000000000000000000000000"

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
