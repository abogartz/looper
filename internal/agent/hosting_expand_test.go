package agent

import "testing"

func TestExpandHostCLIReferences(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		path   string
		want   string
	}{
		{name: "quoted and bare forms", prompt: `run "$LOOPER_HOST_CLI" host whoami then $LOOPER_HOST_CLI host api pulls/1`, path: "/opt/bin/looper", want: "run /opt/bin/looper host whoami then /opt/bin/looper host api pulls/1"},
		{name: "empty path is no-op", prompt: `"$LOOPER_HOST_CLI" host whoami`, path: "", want: `"$LOOPER_HOST_CLI" host whoami`},
		{name: "no references untouched", prompt: "plain prompt", path: "/opt/bin/looper", want: "plain prompt"},
	}
	for _, tc := range cases {
		if got := expandHostCLIReferences(tc.prompt, tc.path); got != tc.want {
			t.Errorf("%s: expandHostCLIReferences() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
