package desktop

import (
	"context"
	"errors"
	"fmt"

	"github.com/outof0/anypick/go/internal/anyerr"
	"github.com/outof0/anypick/go/internal/lock"
	"github.com/outof0/anypick/go/internal/pools"
	"github.com/outof0/anypick/go/internal/refs"
	"github.com/outof0/anypick/go/internal/transport"
)

type AccountPoolRow struct {
	ProviderID string   `json:"providerId"`
	Label      string   `json:"label"`
	Enabled    bool     `json:"enabled"`
	Strategy   string   `json:"strategy"`
	Members    []string `json:"members"`
}

func (b *snapshotBuilder) poolActions(ctx context.Context) {
	b.snap.AccountPools = []AccountPoolRow{}
	if b.srv.Deps.Pools == nil {
		return
	}
	for _, providerID := range b.srv.Deps.Providers.IDs() {
		pv, err := b.srv.Deps.Providers.Get(providerID)
		if err != nil || !pv.CanProxy() {
			continue
		}
		accounts, err := b.srv.Deps.Accounts.List(ctx, providerID)
		if err != nil || len(accounts) == 0 {
			continue
		}
		row := AccountPoolRow{ProviderID: providerID, Label: shortNameOf(b.srv, pv), Strategy: pools.StrategyFailover, Members: []string{}}
		config, err := b.srv.Deps.Pools.GetContext(ctx, providerID)
		if err != nil {
			continue
		}
		if config != nil {
			row.Enabled = config.Enabled && config.Mode == "multi"
			if config.Strategy != "" {
				row.Strategy = config.Strategy
			}
			for _, member := range config.Members {
				if member.Enabled {
					row.Members = append(row.Members, member.Account)
				}
			}
		}
		b.snap.AccountPools = append(b.snap.AccountPools, row)
		if !row.Enabled || len(row.Members) == 0 {
			continue
		}
		adapter := transport.PoolAdapterFor(providerID, transport.ProviderInfo{ID: providerID, CanProxy: pv.CanProxy()}, transport.ManagedBuiltinProxy)
		if owner, ok := pv.(interface{ PoolAdapter() transport.Adapter }); ok {
			adapter = owner.PoolAdapter()
		}
		for _, clientID := range b.srv.Deps.Clients.IDs() {
			if cap := adapter.TransportFor(clientID); cap != transport.ManagedBuiltinProxy && cap != transport.ManagedExternalProxy {
				continue
			}
			id := fmt.Sprintf("pool-%d-%s-%s", b.rev, clientID, providerID)
			source := refs.AccountPoolRef(providerID)
			b.snap.Actions = append(b.snap.Actions, ActionRow{
				ID: id, ClientID: clientID, SourceID: refs.SerializeRef(source),
				Client: clientID, Label: row.Label + " account pool",
				Detail: fmt.Sprintf("%d accounts · %s", len(row.Members), row.Strategy),
				Kind:   "native", Presentation: "app-route", Enabled: true, RouteKind: "pool",
			})
			b.registry[id] = b.srv.routeActivator(clientID, source)
		}
	}
}

func (s *Server) mutatePoolConfigure(ctx context.Context, m Mutate, result Result) Result {
	if s.Deps.Pools == nil || s.Deps.Proxy == nil {
		return result.Fail(serviceUnavailableErr("account pools"))
	}
	pv, err := s.Deps.Providers.Get(m.ProviderID)
	if err != nil || !pv.CanProxy() {
		return result.Fail(anyerr.New("This provider cannot serve an account pool.", "PROXY_UNSUPPORTED"))
	}
	restarted := false
	var holders []refs.Ref
	err = lock.WithMutationLocks(ctx, s.Deps.Root, []string{
		refs.ProviderScope(m.ProviderID), refs.MutationScopeForRef(refs.AccountPoolRef(m.ProviderID)),
	}, func(c context.Context) error {
		for _, name := range m.SourceIDs {
			account, err := s.Deps.Accounts.CachedAccount(c, m.ProviderID, name)
			if err != nil {
				return err
			}
			if account == nil {
				return anyerr.New("A selected pool account is no longer available.", "ACCOUNT_NOT_FOUND")
			}
		}
		if m.Enabled && len(m.SourceIDs) == 0 {
			return anyerr.New("Choose at least one account for this pool.", "INVALID_USAGE")
		}
		previous, err := s.Deps.Pools.GetContext(c, m.ProviderID)
		if err != nil {
			return err
		}
		running, err := s.poolProxyIsRunning(c, m.ProviderID)
		if err != nil {
			return err
		}
		next := pools.Pool{Provider: m.ProviderID, Mode: "multi", Enabled: m.Enabled, Strategy: m.Strategy, Host: "127.0.0.1"}
		if !m.Enabled {
			next.Mode = "single"
		}
		if previous != nil {
			next.Host, next.Port = previous.Host, previous.Port
		}
		for _, name := range m.SourceIDs {
			next.Members = append(next.Members, pools.Member{Account: name, Enabled: true})
		}
		if running && previous != nil {
			oldPrimary := ""
			for _, member := range previous.Members {
				if member.Enabled {
					oldPrimary = member.Account
					break
				}
			}
			primaryKept := false
			for i, member := range next.Members {
				if member.Account == oldPrimary {
					copy(next.Members[1:i+1], next.Members[:i])
					next.Members[0] = member
					primaryKept = true
					break
				}
			}
			if m.Enabled && !primaryKept && s.Deps.Bindings != nil {
				for _, clientID := range s.Deps.Clients.IDs() {
					binding, err := s.Deps.Bindings.GetGlobalContext(c, clientID)
					if err != nil {
						return err
					}
					if binding != nil && refs.SerializeRef(binding.Spec.Source) == refs.SerializeRef(refs.AccountRef(m.ProviderID, oldPrimary)) {
						return anyerr.New("Move apps using the primary account directly to the pool before removing that account.", "POOL_PRIMARY_IN_USE")
					}
				}
			}
			if m.Enabled && !primaryKept && s.Deps.Activation != nil && s.Deps.Activation.ClientProfiles != nil {
				profiles, err := s.Deps.Activation.ClientProfiles.ListAllContext(c)
				if err != nil {
					return err
				}
				for _, named := range profiles {
					capability := pv.AccountAdapter(oldPrimary, false).TransportFor(named.Client)
					proxyBacked := capability == transport.ManagedBuiltinProxy || capability == transport.ManagedExternalProxy || named.Spec.TransportPolicy == "proxy"
					if proxyBacked && refs.SerializeRef(named.Spec.Source) == refs.SerializeRef(refs.AccountRef(m.ProviderID, oldPrimary)) {
						return anyerr.New("Move profiles using the primary account directly to the pool before removing that account.", "POOL_PRIMARY_IN_USE")
					}
				}
			}
			for _, member := range previous.Members {
				if member.Enabled {
					holders = s.Deps.Proxy.KeyHolders(c, m.ProviderID, member.Account)
					break
				}
			}
			// Detached pool state belongs to the old primary member until stop
			// completes. Replacing the config first would lose that identity.
			if err := s.Deps.Proxy.StopPoolProxy(c, m.ProviderID); err != nil {
				return err
			}
		}
		rollback := func(cause error) error {
			if !running || previous == nil {
				return cause
			}
			undo := context.WithoutCancel(c)
			stopErr := s.Deps.Proxy.StopPoolProxy(undo, m.ProviderID)
			if err := s.Deps.Pools.Set(undo, *previous); err != nil {
				return errors.Join(cause, stopErr, err)
			}
			_, restartErr := s.Deps.Proxy.StartPoolProxy(undo, m.ProviderID)
			restarted = restartErr == nil
			return errors.Join(cause, stopErr, restartErr)
		}
		if err := s.Deps.Pools.Set(c, next); err != nil {
			return rollback(err)
		}
		if !running || !m.Enabled {
			return nil
		}
		if _, err := s.Deps.Proxy.StartPoolProxy(c, m.ProviderID); err != nil {
			return rollback(err)
		}
		restarted = true
		if len(next.Members) > 0 {
			holders = append(holders, s.Deps.Proxy.KeyHolders(c, m.ProviderID, next.Members[0].Account)...)
		}
		return nil
	}, 0)
	if restarted {
		seen := map[string]bool{}
		for _, holder := range holders {
			key := refs.SerializeRef(holder)
			if seen[key] {
				continue
			}
			seen[key] = true
			err = errors.Join(err, s.reapplyClientsBoundTo(context.WithoutCancel(ctx), holder, false))
		}
		err = errors.Join(err, s.rehydrateCodexProfiles(context.WithoutCancel(ctx), holders...))
	}
	if err != nil {
		return result.Fail(anyerr.Wrapf(err, "Account pool update could not be completed", "POOL_UPDATE_FAILED", anyerr.WithMutated(restarted)))
	}
	result.Message = "Account pool saved."
	return result
}
