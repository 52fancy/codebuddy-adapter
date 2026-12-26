// codebuddy-adapter is a proxy that exposes CodeBuddy's chat models through
// an Anthropic Messages API.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// Config holds all runtime options, populated from command-line flags.
type Config struct {
	ListenAddr      string
	UpstreamBaseURL string
	Model           string
	Token           string
	UserID          string
	EnterpriseID    string
	Domain          string
	DeviceToken     string
	ReasoningEffort string
	ProxyAPIKey     string
	CredentialsPath string
	TLSCertFile     string
	TLSKeyFile      string
}

func parseFlags() (Config, bool) {
	var cfg Config
	var login bool

	flag.StringVar(&cfg.ListenAddr, "addr", "127.0.0.1:8787", "listen address")
	flag.StringVar(&cfg.UpstreamBaseURL, "base-url", "https://copilot.tencent.com/v2", "CodeBuddy API prefix; chat requests go to <base-url>/chat/completions")
	flag.StringVar(&cfg.Model, "model", "", "upstream model ID; defaults to the latest free model from the upstream catalog; pass Null to forward the model from the request")
	flag.StringVar(&cfg.Token, "token", "", "CodeBuddy access token (overrides the credentials file; not needed with -login)")
	flag.StringVar(&cfg.UserID, "user-id", "", "X-User-Id header sent upstream (filled automatically from the credentials file)")
	flag.StringVar(&cfg.EnterpriseID, "enterprise-id", "", "enterprise ID; sends X-Enterprise-Id and X-Tenant-Id")
	flag.StringVar(&cfg.Domain, "domain", "", "X-Domain header value")
	flag.StringVar(&cfg.DeviceToken, "device-token", "", "X-Device-Token header value (Turing Shield risk token)")
	flag.StringVar(&cfg.ReasoningEffort, "reasoning-effort", "", "send reasoning_effort with upstream requests")
	flag.StringVar(&cfg.ProxyAPIKey, "proxy-api-key", "", "require this key from clients (Authorization: Bearer or x-api-key)")
	flag.StringVar(&cfg.CredentialsPath, "creds-file", defaultCredentialsPath(), "path of the credentials file written by -login")
	flag.StringVar(&cfg.TLSCertFile, "tls-cert", "", "TLS certificate PEM file; enables HTTPS together with -tls-key")
	flag.StringVar(&cfg.TLSKeyFile, "tls-key", "", "TLS private key PEM file; enables HTTPS together with -tls-cert")
	flag.BoolVar(&login, "login", false, "log in to CodeBuddy in the browser, save credentials, and exit")

	flag.Usage = func() {
		output := flag.CommandLine.Output()
		fmt.Fprintf(output, "codebuddy-adapter: Anthropic Messages API proxy for CodeBuddy models\n\nUsage:\n  codebuddy-adapter [options]\n  codebuddy-adapter -login [options]\n\nOptions:\n")
		flag.PrintDefaults()
		fmt.Fprintf(output, "\nExamples:\n  codebuddy-adapter -login\n  codebuddy-adapter -proxy-api-key my-secret\n  codebuddy-adapter -model deepseek-v4.1-flash -addr 127.0.0.1:9000 -proxy-api-key my-secret\n  codebuddy-adapter -proxy-api-key my-secret -tls-cert cert.pem -tls-key key.pem\n")
	}

	flag.Parse()
	cfg.UpstreamBaseURL = strings.TrimRight(cfg.UpstreamBaseURL, "/")
	return cfg, login
}

func main() {
	cfg, login := parseFlags()
	if login {
		creds, err := runLogin(context.Background(), cfg.UpstreamBaseURL, cfg.CredentialsPath, http.DefaultClient, os.Stdout)
		if err != nil {
			log.Fatalf("login failed: %v", err)
		}
		fmt.Printf("Login successful (uid=%s). Credentials saved to %s\n", creds.UID, cfg.CredentialsPath)
		return
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		log.Fatal("-tls-cert and -tls-key must be provided together")
	}

	srv := NewServer(cfg)
	if srv.cfg.Token == "" && srv.credentialStore != nil && srv.credentialStore.HasCredentials() {
		log.Printf("using saved CodeBuddy credentials from %s", srv.cfg.CredentialsPath)
	}
	if srv.cfg.Model == "" {
		model, err := srv.resolveDefaultModel(context.Background())
		if err != nil {
			model = defaultModel
			log.Printf("could not resolve free default model from upstream catalog (%v); using %s", err, model)
		} else {
			log.Printf("default model selected from upstream catalog: %s", model)
		}
		srv.cfg.Model = model
	}
	if srv.cfg.Token == "" && srv.credentialStore != nil {
		go srv.credentialStore.RunAutoRefresh(context.Background())
	}
	if srv.cfg.ProxyAPIKey != "" {
		log.Printf("client authentication enabled (-proxy-api-key)")
	}

	httpsEnabled := srv.cfg.TLSCertFile != ""
	scheme := "http"
	if httpsEnabled {
		scheme = "https"
	}
	httpServer := &http.Server{
		Addr:              srv.cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("codebuddy-adapter listening on %s://%s -> %s/chat/completions (model=%q)",
		scheme, srv.cfg.ListenAddr, srv.cfg.UpstreamBaseURL, srv.cfg.Model)

	var err error
	if httpsEnabled {
		err = httpServer.ListenAndServeTLS(srv.cfg.TLSCertFile, srv.cfg.TLSKeyFile)
	} else {
		err = httpServer.ListenAndServe()
	}
	if err != nil {
		log.Fatal(err)
	}
}
