package main

import "testing"

func TestLoadConfig(t *testing.T) {
	const url = "postgres://db"
	cases := []struct {
		name    string
		env     map[string]string
		want    config
		wantErr bool
	}{
		{"no database", map[string]string{"PORT": "9000"}, config{}, true},
		{"defaults", map[string]string{"DATABASE_URL": url}, config{databaseURL: url, port: "8080"}, false},
		{"own port", map[string]string{"DATABASE_URL": url, "PORT": "9000"}, config{databaseURL: url, port: "9000"}, false},
		{"dev mode", map[string]string{"DATABASE_URL": url, "DEV_MODE": "true"}, config{databaseURL: url, port: "8080", devMode: true}, false},
		{"client IP header", map[string]string{"DATABASE_URL": url, "CLIENT_IP_HEADER": "Fly-Client-IP"}, config{databaseURL: url, port: "8080", clientIPHeader: "Fly-Client-IP"}, false},
		{"dev mode yes", map[string]string{"DATABASE_URL": url, "DEV_MODE": "yes"}, config{}, true},
		{"dev mode TRUE", map[string]string{"DATABASE_URL": url, "DEV_MODE": "TRUE"}, config{}, true},
		{"dev mode 1", map[string]string{"DATABASE_URL": url, "DEV_MODE": "1"}, config{}, true},
		{"dev mode false", map[string]string{"DATABASE_URL": url, "DEV_MODE": "false"}, config{}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadConfig(func(name string) string { return tc.env[name] })

			if got != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("loadConfig = %+v, %v, want %+v and an error: %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
