package app

import (
	"path/filepath"

	"github.com/Icewater1337/fridolin/internal/httpapi"
	"github.com/Icewater1337/fridolin/internal/selfheal"
)

// selfhealStore is the failure and repair log, in the data dir.
func (b *App) selfhealStore() *selfheal.Store {
	return selfheal.NewStore(filepath.Join(AbsPath(b.cfgs.Boot().DataDir), "selfheal"))
}

// selfhealRunbook is the fixes that worked, which the repair step consults.
func (b *App) selfhealRunbook() *selfheal.Runbook {
	return selfheal.NewRunbook(filepath.Join(AbsPath(b.cfgs.Boot().DataDir), "selfheal"))
}

func (b *App) newSelfHealAPI() *httpapi.SelfHealAPI {
	return &httpapi.SelfHealAPI{
		Mode:   func() string { return b.cfgs.Get().SelfHeal.Mode },
		Recent: b.selfhealStore().Recent,
	}
}
