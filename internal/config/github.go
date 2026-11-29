package config

import "regexp"

var appIssuerPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func (c *Config) validateGitHubApp(p *problems) {
	if c.GitHubApp == nil {
		return
	}
	if c.Version != DaemonVersion {
		p.add("github_app", "GitHub App settings require version 2")
	}
	if !appIssuerPattern.MatchString(c.GitHubApp.Issuer) {
		p.add("github_app.issuer", "requires the App client ID or application ID, not a secret")
	}
	if c.GitHubApp.InstallationID <= 0 {
		p.add("github_app.installation_id", "requires a positive numeric installation ID")
	}
}
