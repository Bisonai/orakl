package dal

import (
	"testing"

	"bisonai.com/orakl/node/pkg/dal/apiv2"
)

func TestWSMaxConnectionsPerKey(t *testing.T) {
	cases := []struct {
		env     string
		want    int
		wantErr bool
	}{
		{"", apiv2.DefaultWSMaxConnectionsPerKey, false},
		{"0", 0, false},
		{"25", 25, false},
		{"-1", 0, true},
		{"ten", 0, true},
	}
	for _, c := range cases {
		t.Setenv(envWSMaxConnectionsPerKey, c.env)
		got, err := wsMaxConnectionsPerKey()
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%q: got %d, %v; want %d, err=%v", c.env, got, err, c.want, c.wantErr)
		}
	}
}
