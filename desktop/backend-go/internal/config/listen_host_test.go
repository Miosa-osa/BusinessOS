package config

import "testing"

func TestListenHostBindsLoopbackOutsideProduction(t *testing.T) {
	cases := []struct {
		name   string
		config Config
		want   string
	}{
		{
			name:   "development binds loopback so the unauthenticated Optimal proxy stays local",
			config: Config{Environment: "development", DeploymentMode: string(DeploymentLocal)},
			want:   "127.0.0.1",
		},
		{
			name:   "production binds every interface",
			config: Config{Environment: "production", DeploymentMode: string(DeploymentCloud)},
			want:   "0.0.0.0",
		},
		{
			name:   "cloud binds every interface",
			config: Config{Environment: "development", DeploymentMode: string(DeploymentCloud)},
			want:   "0.0.0.0",
		},
		{
			name:   "an explicit host wins",
			config: Config{Environment: "development", ServerHost: "192.168.1.10"},
			want:   "192.168.1.10",
		},
	}

	for _, tc := range cases {
		if got := tc.config.ListenHost(); got != tc.want {
			t.Errorf("%s: ListenHost() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
