package cmd

import "testing"

func TestCheckEnrollTrust(t *testing.T) {
	cases := []struct {
		name        string
		tunnel      bool
		fingerprint string
		insecure    bool
		wantErr     bool
	}{
		{"direct without fingerprint fails closed", false, "", false, true},
		{"direct with fingerprint", false, "sha256:abcd", false, false},
		{"direct explicit insecure opt-in", false, "", true, false},
		{"tunnel uses normal HTTPS", true, "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkEnrollTrust(tc.tunnel, tc.fingerprint, tc.insecure)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkEnrollTrust() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
