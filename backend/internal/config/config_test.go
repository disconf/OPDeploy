package config

import "testing"

func TestResolveRepoBaseURL(t *testing.T) {
	cases := []struct {
		name, base, override, publicHost, want string
	}{
		{"真实地址保持不变", "http://172.28.68.53:8081", "", "", "http://172.28.68.53:8081"},
		{"显式覆盖优先", "http://172.28.68.53:8081", "http://10.0.0.9:9000/repo", "", "http://10.0.0.9:9000/repo"},
		{"环回地址用公网主机推导", "http://127.0.0.1:8081", "", "172.28.68.53", "http://172.28.68.53:8081"},
		{"环回无公网主机时原样保留", "http://127.0.0.1:8081", "", "", "http://127.0.0.1:8081"},
		{"尾部斜杠归一化", "http://172.28.68.53:8081/", "", "", "http://172.28.68.53:8081"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPDEPLOY_REPO_URL", tc.override)
			t.Setenv("OPDEPLOY_PUBLIC_HOST", tc.publicHost)
			if got := resolveRepoBaseURL(tc.base); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
