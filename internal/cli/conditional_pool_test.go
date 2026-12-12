package cli

import "testing"

func TestConditionalPoolUsage(t *testing.T) {
	c := New(nil, nil, nil, nil) // Invalid usage must not access the repository.
	for _, args := range [][]string{
		{"init", "--if-unregistered"},
		{"init", "--if-paused-single"},
		{"init", "--builder-pool", "--if-unregistered", "--if-paused-single"},
		{"init", "--builder-pool", "--if-paused-single", "--use-main-worktree"},
		{"init", "--builder-pool", "--if-unregistered=false"},
		{"init", "--builder-pool", "--if-paused-single", "--if-paused-single=false"},
		{"resume", "--if-paused-single"},
	} {
		got := invoke(t.Context(), c, ".", args...)
		if got.code != 2 || got.stdout != "" || got.stderr == "" {
			t.Errorf("%v: %+v", args, got)
		}
	}
}
