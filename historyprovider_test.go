package core

import "testing"

func TestContainerAdapter_HistoryProviderIsDeclaredByAnyPluginAndSeenByAll(t *testing.T) {
	pmaas := &PMAAS{}
	provider := &containerAdapter{pmaas: pmaas}
	other := &containerAdapter{pmaas: pmaas}

	if other.HistoryProviderDeclared() {
		t.Fatal("no provider has declared yet")
	}

	provider.DeclareHistoryProvider()

	if !other.HistoryProviderDeclared() {
		t.Fatal("a plugin must see the declaration of another")
	}
}
