package platform

import "testing"

func TestClassifyEffectDetach(t *testing.T) {
	cases := []struct {
		hits    int64
		page    string
		want    string
		wantErr bool
	}{
		{hits: 1, page: "ok", want: effectDetachReleased},
		{hits: 1, page: "pending", want: effectDetachReleased},
		{hits: 0, page: "err", want: effectDetachFailed},
		{hits: 0, page: "pending", want: effectDetachStuck},
		{hits: 0, page: "", want: effectDetachStuck},
		{hits: 2, page: "ok", wantErr: true},
		{hits: 1, page: "err", wantErr: true},
		{hits: 0, page: "ok", wantErr: true},
	}
	for _, c := range cases {
		got, err := classifyEffectDetach(c.hits, c.page)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("classifyEffectDetach(%d, %q) = %q, %v; want %q, err=%t", c.hits, c.page, got, err, c.want, c.wantErr)
		}
	}
}
