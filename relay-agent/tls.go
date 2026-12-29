package main

import "crypto/tls"

// DSS Pro on 172.16.3.2 uses a self-signed appliance certificate on the LAN.
// This config is only applied to the explicitly configured LAN BaseURL host.
func insecureTLSConfig() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
}
