package config

import "testing"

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
	t.Setenv("MCP_DELEGATION_VERIFY_TOKEN", "vtok")
	t.Setenv("AIQG_DASHBOARD_URL", "http://aiqg:8095")
	t.Setenv("MCP_DELEGATE_NAME", "")
	c := Load().Delegation
	if c == nil || !c.Enabled || c.Token != "tok" || c.VerifyToken != "vtok" || c.DashboardURL != "http://aiqg:8095" ||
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
	t.Setenv("MCP_DELEGATION_VERIFY_TOKEN", "vtok")
	t.Setenv("AIQG_DASHBOARD_URL", "http://aiqg:8095")
	c := Load().AskDelegation
	if c == nil || !c.Enabled || c.Token != "x" || c.VerifyToken != "vtok" || c.DashboardURL != "http://aiqg:8095" ||
		c.Port != DefaultAskDelegationPort {
		t.Fatalf("got %+v", c)
	}
}
