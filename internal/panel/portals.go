package panel

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

type addPortalReq struct {
	Tenant string `json:"tenant"`
	Name   string `json:"name"`
	Mode   string `json:"mode"`
	Via    string `json:"via,omitempty"` // optional exit service name in tenant
}

func (p *Plugin) addPortal(r *http.Request, by map[string]string) error {
	req, err := httpapi.Decode[addPortalReq](r.Body)
	if err != nil {
		return err
	}
	who := by[req.Tenant]
	if who == "" {
		return errNotFound
	}
	if !conf.ValidName(req.Name) {
		return fmt.Errorf("invalid portal name %q", req.Name)
	}
	mode := cmp.Or(req.Mode, conf.Audit)
	if mode != conf.Audit && mode != conf.Enforce {
		return fmt.Errorf("invalid mode %q: want audit or enforce", mode)
	}
	full := conf.FullName(req.Name, req.Tenant)
	obj := conf.Object{
		Kind:     conf.KindPortal,
		Name:     full,
		Settings: []conf.Setting{{Key: "Mode", Value: mode}},
	}
	if req.Via != "" {
		if err := obj.Attach(req.Via, []string{conf.DefaultRoute}, false); err != nil {
			return err
		}
	}
	_, _, err = core.Update(p.objects, func(st *core.State) (core.Change, error) {
		if _, err := st.Object(conf.KindPortal, full); err == nil {
			return core.Change{}, fmt.Errorf("portal %s already exists", full)
		}
		return core.Change{Put: []conf.Object{obj}}, nil
	})
	done(err, "portal created", "by", who, "portal", full, "mode", mode)
	return err
}

func (p *Plugin) removePortal(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	_, err := p.objects.Apply(core.Change{Remove: []conf.Key{{Kind: conf.KindPortal, Name: name}}})
	done(err, "portal removed", "by", who, "portal", name)
	return err
}

func (p *Plugin) portalObserved(w http.ResponseWriter, r *http.Request, by map[string]string) {
	name := r.PathValue("name")
	if by[conf.TenantOf(name)] == "" {
		httpapi.Reply(w, nil, errNotFound)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	page, err := p.portals.Observe(r.Context(), core.PortalQuery{
		Portal: name,
		Kind:   q.Get("kind"),
		Status: q.Get("status"),
		Search: q.Get("search"),
		Client: q.Get("client"),
		Sort:   q.Get("sort"),
		Limit:  limit,
		Offset: offset,
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	httpapi.Reply(w, page, err)
}

func (p *Plugin) portalRules(w http.ResponseWriter, r *http.Request, by map[string]string) {
	name := r.PathValue("name")
	if by[conf.TenantOf(name)] == "" {
		httpapi.Reply(w, nil, errNotFound)
		return
	}
	rules, err := p.portals.Rules(r.Context(), name)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	httpapi.Reply(w, rules, err)
}

func (p *Plugin) portalAudit(w http.ResponseWriter, r *http.Request, by map[string]string) {
	name := r.PathValue("name")
	if by[conf.TenantOf(name)] == "" {
		httpapi.Reply(w, nil, errNotFound)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	beforeID, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	entries, err := p.portals.AuditLog(r.Context(), name, limit, beforeID)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	httpapi.Reply(w, entries, err)
}

func (p *Plugin) portalSetMode(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	type modeReq struct {
		Mode   string `json:"mode"`
		Reason string `json:"reason"`
	}
	body, err := httpapi.Decode[modeReq](r.Body)
	if err != nil {
		return err
	}
	err = p.portals.SetMode(r.Context(), name, body.Mode, core.AuditActor{
		Actor:  who,
		Source: "panel",
		Reason: strings.TrimSpace(body.Reason),
	})
	done(err, "portal mode changed", "by", who, "portal", name, "mode", body.Mode)
	return err
}

func (p *Plugin) portalDecide(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[core.PortalDecision](r.Body)
	if err != nil {
		return err
	}
	if len(req.Changes) == 0 {
		return errors.New("at least one change is required")
	}
	req.Portal = name
	req.Actor = core.AuditActor{
		Actor:  who,
		Source: "panel",
		Reason: strings.TrimSpace(req.Actor.Reason),
		Meta:   req.Actor.Meta,
	}
	err = p.portals.Decide(r.Context(), req)
	done(err, "portal rules changed", "by", who, "portal", name, "count", len(req.Changes))
	return err
}

func (p *Plugin) portalAllowObserved(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	req, err := httpapi.Decode[core.AllowObservedRequest](r.Body)
	if err != nil {
		return err
	}
	req.Portal = name
	req.Actor = core.AuditActor{
		Actor:  who,
		Source: "panel:bulk-allow",
		Reason: strings.TrimSpace(req.Actor.Reason),
		Meta:   req.Actor.Meta,
	}
	_, err = p.portals.AllowObserved(r.Context(), req)
	done(err, "portal allowed observed", "by", who, "portal", name, "enforce", req.Enforce)
	return err
}

func (p *Plugin) portalClearObserved(r *http.Request, by map[string]string) error {
	name := r.PathValue("name")
	who := by[conf.TenantOf(name)]
	if who == "" {
		return errNotFound
	}
	err := p.portals.ClearObserved(r.Context(), name, core.AuditActor{Actor: who, Source: "panel"})
	done(err, "portal observed cleared", "by", who, "portal", name)
	return err
}
