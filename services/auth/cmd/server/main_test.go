package main

import "testing"

func TestCheckRedisVersionInfo(t *testing.T) {
	cases := []struct {
		name    string
		info    string
		wantErr bool
	}{
		{"at floor", "# Server\r\nredis_version:5.0.0\r\nother:x\r\n", false},
		{"above floor", "# Server\r\nredis_version:7.4.10\r\n", false},
		{"below floor", "# Server\r\nredis_version:4.0.11\r\n", true},
		{"well below floor", "# Server\r\nredis_version:3.2.1\r\n", true},
		{"missing version line", "# Server\r\nsomething_else:1\r\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRedisVersionInfo(tc.info, 5)
			if (err != nil) != tc.wantErr {
				t.Errorf("checkRedisVersionInfo(%q, 5) error = %v, wantErr %v", tc.info, err, tc.wantErr)
			}
		})
	}
}
