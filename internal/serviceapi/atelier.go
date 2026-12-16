package serviceapi

import (
	"context"

	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
)

type AtelierVersion struct {
	Core     Versions         `json:"core"`
	Mac      *macapp.Versions `json:"mac,omitempty"`
	MacError string           `json:"mac_error,omitempty"`
}

// Installed builds are readable without a working service manager or provider.
func (s *svc) registerVersion(reg *rpc.Registry) {
	var read func(context.Context) (macapp.Versions, error)
	if s.platform == service.MacOS && s.macReport != nil {
		read = macapp.SharedVersions(s.life, s.macReport)
	}
	rpc.Register(reg, rpc.Spec{Name: "atelier.version", Summary: "Read installed and running Core builds, channel and pending activation, including Atelier.app on Mac.", Safety: rpc.ReadOnly, Examples: []rpc.Example{{Title: "Check builds", Params: struct{}{}}}}, func(ctx context.Context, _ struct{}) (AtelierVersion, error) {
		v := AtelierVersion{Core: s.readOne(ctx, Atelier).Versions}
		if s.platform == service.MacOS {
			if read == nil {
				v.MacError = "Mac helper unavailable"
				return v, nil
			}
			m, err := read(ctx)
			if err != nil {
				v.MacError = err.Error()
				return v, nil
			}
			v.Mac = &m
			if m.Installed != nil && m.Installed.Core != "" {
				v.Core.Installed = m.Installed.Core
				v.Core.NeedsRestart = coreDiffers(v.Core.Running, v.Core.Installed)
			}
		}
		return v, nil
	})
}
