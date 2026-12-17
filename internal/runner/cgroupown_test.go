package runner

import "testing"

// A session's cgroup is only its own when systemd-run gave it a transient
// scope. When the user bus is down every claude lands in the shared login
// scope, whose memory.current is the whole login's RAM (page cache included):
// counting that once per session made three sessions "use" 46 GB against the
// 45 GB budget, and the fleet paged bubbles out mid-turn, every launch.
func TestOnlyOwnScopeCountsAsSessionCgroup(t *testing.T) {
	for path, want := range map[string]bool{
		"/user.slice/user-1001.slice/user@1001.service/app.slice/run-r3f2a.scope": true,
		"/user.slice/user-1001.slice/user@1001.service/run-p1234-i1235.scope":     true,
		"/user.slice/user-1001.slice/session-135874.scope":                        false,
		"/user.slice/user-1001.slice/user@1001.service/init.scope":                false,
		"/system.slice/ssh.service":                                               false,
		"/": false,
	} {
		if got := isOwnScope(path); got != want {
			t.Errorf("isOwnScope(%q) = %v, want %v", path, got, want)
		}
	}
}
