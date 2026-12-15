package config

import "testing"

const (
	testVerifyTok    = "vtok"
	testDashboardURL = "http://aiqg:8095"
)

func TestDelegationConfig_DefaultOff(t *testing.T) {
	t.Setenv("MCP_DELEGATION_ENABLED", "")
	t.Setenv("MCP_DELEGATE_TOKEN", "x")
	if c := Load(); c.Delegation != nil {
		t.Fatalf("delegation should be nil by default, got %+v", c.Delegation)
	}
}

func TestDelegationConfig_FromEnv(t *testing.T) {
	t.Setenv("MCP_DELEGATION_ENABLED", "true")
	t.Setenv("MCP_DELEGATE_TOKEN", "tok")
	t.Setenv("MCP_DELEGATION_VERIFY_TOKEN", testVerifyTok)
	t.Setenv("AIQG_DASHBOARD_URL", testDashboardURL)
	t.Setenv("MCP_DELEGATE_NAME", "")
	c := Load().Delegation
	if c == nil || !c.Enabled || c.Token != "tok" || c.VerifyToken != testVerifyTok || c.DashboardURL != testDashboardURL ||
		c.Name != "aether-be" || c.CacheTTL != DefaultDelegationCacheTTL || c.Port != DefaultDelegationPort {
		t.Fatalf("got %+v", c)
	}
}

func TestAskDelegationConfig(t *testing.T) {
	t.Setenv("MCP_ASK_DELEGATION_ENABLED", "false")
	t.Setenv("MCP_ASK_DELEGATE_TOKEN", "x")
	if c := Load(); c.AskDelegation != nil {
		t.Fatalf("ask delegation should be off, got %+v", c.AskDelegation)
	}
	t.Setenv("MCP_ASK_DELEGATION_ENABLED", "true")
	t.Setenv("MCP_DELEGATION_VERIFY_TOKEN", testVerifyTok)
	t.Setenv("AIQG_DASHBOARD_URL", testDashboardURL)
	c := Load().AskDelegation
	if c == nil || !c.Enabled || c.Token != "x" || c.VerifyToken != testVerifyTok || c.DashboardURL != testDashboardURL ||
		c.Port != DefaultAskDelegationPort {
		t.Fatalf("got %+v", c)
	}
}
