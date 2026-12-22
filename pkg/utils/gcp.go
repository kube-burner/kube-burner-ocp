// Copyright 2025 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package utils

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// GCPCloudRouterProvider implements BCCRouteServerProvider for GCP Cloud Router.
// On GCP the cluster nodes are Network Connectivity Center router appliances that peer with a Cloud Router,
// usually with two BGP sessions per node (one per Cloud Router interface), both with the node IP as peer IP.
//
//   - T1/T1.5: the routes the Cloud Router learned from each BGP session (routers.listBgpRoutes), stamped
//     per session. Every session is listed in every round, so T1/T1.5 resolution is about
//     (sessions + 1) / --gcp-api-qps.
//   - T2: GCP exposes no Cloud Router FIB state, so ReportsFIB is false and T2 is recorded with T3.
//     getRouterStatus bestRoutesForRouter (routes the Cloud Router selected) was tested as a T2 source, but in
//     13 samples on a live cluster it never listed a route before bestRoutes did.
//   - T3/T3.5: the dynamic routes the Cloud Router programmed into its VPC (routers.getRouterStatus
//     bestRoutes), per next hop: T3 when the route is programmed via the first node, T3.5 via every node.
//     bestRoutes only lists the best (ECMP) paths, so T3.5 assumes all nodes advertise with equal MED,
//     as OVN-Kubernetes does.
//
// When T1.5 or T3.5 of a watched subnet lags its first sighting by gcpLateAfter, the sessions or nodes still missing
// it are logged at debug level, and again the ones that came late once it is complete, to tell which nodes lag.
//
// T1.5 and T3.5 count only the sessions (and their nodes) that getRouterStatus currently reports UP, so a session
// that is down or removed, e.g. by the T6 BGP peer removal (--enable-peer-removal), does not block them. A session
// deleted between the status call and its listing (listBgpRoutes 404) is skipped instead of failing the round.
//
// Credentials come from Application Default Credentials (GOOGLE_APPLICATION_CREDENTIALS or gcloud auth).
// Only IPv4 routes are queried, since listBgpRoutes requires an address family.
type GCPCloudRouterProvider struct {
	client     *compute.RoutersClient
	limiter    *rate.Limiter // keeps per-session polling within the Compute API read quota
	projectID  string
	region     string // Cloud Router is a regional resource
	routerName string

	// Discovered once at startup from the Cloud Router
	network        string            // VPC network the Cloud Router belongs to
	networkProject string            // project of the VPC network (the host project with Shared VPC)
	routingMode    string            // VPC dynamic routing mode (REGIONAL or GLOBAL); empty if it could not be read
	peers          []string          // router appliance BGP session names
	peerNextHops   []string          // distinct router appliance IPs, the next hops of the dynamic routes they advertise
	sessionNextHop map[string]string // BGP session -> its router appliance IP

	mu         sync.Mutex
	upSessions map[string]bool      // sessions UP in the latest getRouterStatus; T1.5/T3.5 count only these
	noneUp     bool                 // the latest getRouterStatus reported no session UP, so upSessions holds all
	ribSeen    sightings            // prefix -> BGP session -> when its learned routes first contained the prefix
	tableSeen  sightings            // subnet -> next hop -> when the VPC dynamic routes first contained it via that next hop
	watched    map[string]bool      // subnets passed to CheckRouteTables; only their learned routes are reported as late
	lateLogged map[string]lateState // "T1.5 <prefix>" or "T3.5 <subnet>" -> what has been logged about it
}

// gcpLateAfter is how long after its first sighting a route that is not yet seen everywhere is reported as late.
const gcpLateAfter = 2 * time.Second

// lateState tracks the late-route log lines already written for one prefix and metric (T1.5 or T3.5).
type lateState int

const (
	lateNone     lateState = iota
	latePending            // the missing sessions or nodes were logged
	lateComplete           // the late ones were logged once the route was seen everywhere
)

// NewGCPCloudRouterProvider creates a new GCP Cloud Router provider and discovers its router appliance BGP peers.
// apiQPS caps the Compute API requests per second the provider sends.
func NewGCPCloudRouterProvider(projectID, region, routerName string, apiQPS float64) (*GCPCloudRouterProvider, error) {
	if projectID == "" || region == "" || routerName == "" {
		return nil, fmt.Errorf("GCP project, region and Cloud Router name are required")
	}
	if apiQPS <= 0 {
		return nil, fmt.Errorf("GCP API QPS must be positive, got %v", apiQPS)
	}

	ctx := context.Background()
	client, err := compute.NewRoutersRESTClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to create GCP Cloud Router client: %w", err)
	}

	p := &GCPCloudRouterProvider{
		client:         client,
		limiter:        rate.NewLimiter(rate.Limit(apiQPS), 1),
		projectID:      projectID,
		region:         region,
		routerName:     routerName,
		ribSeen:        sightings{},
		tableSeen:      sightings{},
		watched:        map[string]bool{},
		lateLogged:     map[string]lateState{},
		sessionNextHop: map[string]string{},
		upSessions:     map[string]bool{},
	}
	if err := p.discoverPeers(ctx); err != nil {
		client.Close()
		return nil, err
	}
	// Until the first getRouterStatus, every configured session counts
	for _, peer := range p.peers {
		p.upSessions[peer] = true
	}
	log.Infof("Using %d BGP sessions to %d router appliances of Cloud Router %s in VPC %s: %s",
		len(p.peers), len(p.peerNextHops), routerName, p.network, strings.Join(p.peerNextHops, ", "))
	p.logRoutingMode(ctx)
	// A T1 round is one getRouterStatus plus one listBgpRoutes per session; T3 polls (up to 4 requests/s while
	// routes are pending) share the same budget, so the real resolution is somewhat coarser
	if perRound := float64(len(p.peers) + 1); apiQPS < perRound {
		log.Warnf("--gcp-api-qps %v: each T1/T1.5 round takes %.0f requests (%d BGP sessions + 1), so T1/T1.5 resolution is ~%v or coarser; --gcp-api-qps %.0f gives ~1s if the project's Compute API read quota allows it",
			apiQPS, perRound, len(p.peers), time.Duration(perRound/apiQPS*float64(time.Second)).Round(100*time.Millisecond), perRound+4)
	}
	return p, nil
}

// discoverPeers reads the Cloud Router and keeps its enabled router appliance BGP peers. Other peers
// (Cloud VPN, Interconnect) do not advertise the cluster's networks, so they would block T1.5.
func (p *GCPCloudRouterProvider) discoverPeers(ctx context.Context) error {
	if err := p.limiter.Wait(ctx); err != nil {
		return err
	}
	router, err := p.client.Get(ctx, &computepb.GetRouterRequest{Project: p.projectID, Region: p.region, Router: p.routerName})
	if err != nil {
		return fmt.Errorf("failed to read Cloud Router %s: %w", p.routerPath(), err)
	}
	p.network = path.Base(router.GetNetwork())
	p.networkProject = p.projectID
	parts := strings.Split(router.GetNetwork(), "/") // .../projects/<project>/global/networks/<network>
	if i := slices.Index(parts, "projects"); i >= 0 && i+1 < len(parts) {
		p.networkProject = parts[i+1]
	}

	for _, peer := range router.GetBgpPeers() {
		if peer.GetRouterApplianceInstance() == "" || peer.GetPeerIpAddress() == "" || peer.GetEnable() == computepb.RouterBgpPeer_FALSE.String() {
			continue
		}
		p.peers = append(p.peers, peer.GetName())
		p.sessionNextHop[peer.GetName()] = peer.GetPeerIpAddress()
		p.peerNextHops = append(p.peerNextHops, peer.GetPeerIpAddress())
	}
	if len(p.peers) == 0 {
		return fmt.Errorf("cloud Router %s has no enabled router appliance BGP peers", p.routerPath())
	}
	slices.Sort(p.peers)
	slices.Sort(p.peerNextHops)
	p.peerNextHops = slices.Compact(p.peerNextHops)
	return nil
}

// logRoutingMode reads and logs the VPC's dynamic routing mode, which decides where the Cloud Router programs its
// dynamic routes: bestRoutes, and so T3/T3.5, only covers the Cloud Router's own region. The mode only informs the
// reader of the results, so failing to read it is a warning.
func (p *GCPCloudRouterProvider) logRoutingMode(ctx context.Context) {
	networks, err := compute.NewNetworksRESTClient(ctx)
	if err == nil {
		defer networks.Close()
		err = p.limiter.Wait(ctx)
	}
	if err != nil {
		log.Warnf("Cannot read the dynamic routing mode of VPC %s: %v", p.network, err)
		return
	}
	network, err := networks.Get(ctx, &computepb.GetNetworkRequest{Project: p.networkProject, Network: p.network})
	if err != nil {
		log.Warnf("Cannot read the dynamic routing mode of VPC %s (needs compute.networks.get on project %s): %v", p.network, p.networkProject, err)
		return
	}
	p.routingMode = network.GetRoutingConfig().GetRoutingMode()
	switch p.routingMode {
	case computepb.NetworkRoutingConfig_GLOBAL.String():
		log.Infof("VPC %s dynamic routing mode is GLOBAL: routes are also programmed in other regions, but T3/T3.5 only cover region %s", p.network, p.region)
	case computepb.NetworkRoutingConfig_REGIONAL.String():
		log.Infof("VPC %s dynamic routing mode is REGIONAL: routes are programmed only in region %s, which T3/T3.5 cover", p.network, p.region)
	default:
		log.Infof("VPC %s dynamic routing mode is %q; T3/T3.5 only cover region %s", p.network, p.routingMode, p.region)
	}
}

// routerPath returns the Cloud Router's identifier for log and error messages.
func (p *GCPCloudRouterProvider) routerPath() string {
	return fmt.Sprintf("projects/%s/regions/%s/routers/%s", p.projectID, p.region, p.routerName)
}

// GetRoutes returns the routes the Cloud Router currently learns from its BGP sessions (T1/T1.5).
// A getRouterStatus call first refreshes which sessions are up, so a removed session is not listed. Every session
// that is up is then listed, in parallel, and stamped when its own listing returns a prefix: FirstSeen is the
// earliest session sighting, AllSeen the latest first sighting once every session that is up has learned the prefix.
// Every session is listed in every round: numLearnedRoutes lags the listings, so it cannot tell which changed.
// If any query fails the round is reported as an error, since it is not a complete snapshot;
// sightings from the sessions that answered are kept, so no first sighting is lost.
func (p *GCPCloudRouterProvider) GetRoutes(ctx context.Context) ([]RouteInfo, error) {
	if _, _, err := p.routerStatus(ctx, "T1/T1.5 session status"); err != nil {
		return nil, err
	}
	p.mu.Lock()
	up := p.upPeers()
	p.mu.Unlock()

	answers, errs := p.listSessions(ctx, up)
	p.mu.Lock()
	defer p.mu.Unlock()
	current := map[string]bool{}
	for _, a := range answers {
		for prefix := range a.prefixes {
			p.ribSeen.record(prefix, a.session, a.at)
			current[prefix] = true
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	up = p.upPeers()
	now := time.Now().UTC()
	routes := make([]RouteInfo, 0, len(current))
	for prefix := range current {
		first, all := p.ribSeen.spanOf(prefix, up)
		routes = append(routes, RouteInfo{Prefix: prefix, FirstSeen: first, AllSeen: all})
		if p.watched[prefix] {
			p.logLate("T1.5", "BGP sessions", prefix, p.ribSeen[prefix], up, first, all, now)
		}
	}
	return routes, nil
}

// routerStatus calls getRouterStatus, updates which sessions are up, and returns the status with the time it was
// received. what names the query in the duration log.
func (p *GCPCloudRouterProvider) routerStatus(ctx context.Context, what string) (*computepb.RouterStatus, time.Time, error) {
	if err := p.limiter.Wait(ctx); err != nil {
		return nil, time.Time{}, err
	}
	start := time.Now()
	resp, err := p.client.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{
		Project: p.projectID, Region: p.region, Router: p.routerName,
	})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("failed to read status of Cloud Router %s: %w", p.routerPath(), err)
	}
	at := time.Now().UTC()
	log.Debugf("%s: query took %v", what, at.Sub(start).Round(time.Millisecond))
	p.updateSessions(resp.GetResult())
	return resp.GetResult(), at, nil
}

// updateSessions makes T1.5/T3.5 count only the router appliance sessions getRouterStatus reports UP. A session that
// is down or was removed (absent from the status) would otherwise block them forever, and is not listed while it
// is not up. If no session is reported UP, every configured session counts, since a
// status without session states would otherwise stop T1 polling altogether.
func (p *GCPCloudRouterProvider) updateSessions(status *computepb.RouterStatus) {
	up := map[string]bool{}
	for _, peer := range status.GetBgpPeerStatus() {
		if peer.GetStatus() == computepb.RouterStatusBgpPeerStatus_UP.String() && slices.Contains(p.peers, peer.GetName()) {
			up[peer.GetName()] = true
		}
	}
	noneUp := len(up) == 0
	if noneUp {
		for _, peer := range p.peers {
			up[peer] = true
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if maps.Equal(up, p.upSessions) && noneUp == p.noneUp {
		return
	}
	p.upSessions, p.noneUp = up, noneUp
	var down []string
	for _, peer := range p.peers {
		if !up[peer] {
			down = append(down, peer)
		}
	}
	switch {
	case noneUp:
		log.Warnf("Cloud Router %s reports no router appliance BGP session UP; T1.5/T3.5 count all %d configured sessions", p.routerPath(), len(p.peers))
	case len(down) == 0:
		log.Infof("BGP sessions counted for T1.5/T3.5: all %d up", len(p.peers))
	default:
		log.Infof("BGP sessions counted for T1.5/T3.5: %d of %d up; down or removed: %s", len(up), len(p.peers), strings.Join(down, ", "))
	}
}

// dropSession stops counting a session that no longer exists on the Cloud Router, until a later getRouterStatus
// reports it UP again.
func (p *GCPCloudRouterProvider) dropSession(peer string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.upSessions[peer] {
		delete(p.upSessions, peer)
		log.Infof("BGP session %s no longer exists on Cloud Router %s; not counted for T1.5/T3.5", peer, p.routerPath())
	}
}

// isGCPNotFound reports whether err is a Compute API 404, e.g. for a BGP session that was deleted.
func isGCPNotFound(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

// upPeers returns the sessions that count for T1.5, in order. Callers hold p.mu.
func (p *GCPCloudRouterProvider) upPeers() []string {
	var up []string
	for _, peer := range p.peers {
		if p.upSessions[peer] {
			up = append(up, peer)
		}
	}
	return up
}

// upNextHops returns the router appliance IPs with at least one session up; they count for T3.5. Callers hold p.mu.
func (p *GCPCloudRouterProvider) upNextHops() []string {
	var nextHops []string
	for _, peer := range p.upPeers() {
		if ip := p.sessionNextHop[peer]; !slices.Contains(nextHops, ip) {
			nextHops = append(nextHops, ip)
		}
	}
	slices.Sort(nextHops)
	return nextHops
}

// learnedRoutes returns the IPv4 prefixes the Cloud Router learned from one BGP session.
func (p *GCPCloudRouterProvider) learnedRoutes(ctx context.Context, peer string) (map[string]bool, error) {
	it := p.client.ListBgpRoutes(ctx, &computepb.ListBgpRoutesRoutersRequest{
		Project:       p.projectID,
		Region:        p.region,
		Router:        p.routerName,
		Peer:          proto.String(peer),
		RouteType:     proto.String(computepb.ListBgpRoutesRoutersRequest_LEARNED.String()),
		AddressFamily: proto.String(computepb.ListBgpRoutesRoutersRequest_IPV4.String()),
	})
	prefixes := map[string]bool{}
	for {
		route, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return prefixes, nil
		}
		if err != nil {
			return nil, fmt.Errorf("failed to list routes learned from BGP peer %s: %w", peer, err)
		}
		if prefix := route.GetDestination().GetPrefix(); prefix != "" {
			prefixes[prefix] = true
		}
	}
}

// CheckRouteTables reads the dynamic routes the Cloud Router programmed into its VPC (T3/T3.5).
// FirstSeen is when a subnet was first programmed via any router appliance; AllSeen is set once it is
// programmed via every one with a session up (when the last of those next hops first had it).
func (p *GCPCloudRouterProvider) CheckRouteTables(ctx context.Context, subnets []string) (map[string]RouteTableStatus, error) {
	status, at, err := p.routerStatus(ctx, "T3/T3.5")
	if err != nil {
		return nil, err
	}

	// With global dynamic routing, bestRoutes also holds routes from other regions' Cloud Routers;
	// only next hops of this router's peers count.
	wanted := map[string]bool{}
	for _, subnet := range subnets {
		wanted[subnet] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, route := range status.GetBestRoutes() {
		nextHop := route.GetNextHopIp()
		if wanted[route.GetDestRange()] && slices.Contains(p.peerNextHops, nextHop) {
			p.tableSeen.record(route.GetDestRange(), nextHop, at)
		}
	}

	found := make(map[string]RouteTableStatus, len(subnets))
	upNextHops := p.upNextHops()
	for _, subnet := range subnets {
		first, all := p.tableSeen.spanOf(subnet, upNextHops)
		found[subnet] = RouteTableStatus{FirstSeen: first, AllSeen: all}
		p.watched[subnet] = true
		p.logLate("T3.5", "router appliances", subnet, p.tableSeen[subnet], upNextHops, first, all, at)
	}
	return found, nil
}

// logLate logs, at debug level, the members (BGP sessions or router appliance IPs) holding up what (T1.5 or T3.5) of
// prefix: once, gcpLateAfter after its first sighting, the members still missing it, and once it is seen by every
// member, those that first saw it more than gcpLateAfter after the first one, latest first. seen maps members to
// their first sighting. Callers hold p.mu.
func (p *GCPCloudRouterProvider) logLate(what, kind, prefix string, seen map[string]time.Time, members []string, first, all, now time.Time) {
	if first.IsZero() {
		return
	}
	key := what + " " + prefix
	state := p.lateLogged[key]
	switch {
	case all.IsZero() && state == lateNone && now.Sub(first) >= gcpLateAfter:
		var missing []string
		for _, member := range members {
			if _, ok := seen[member]; !ok {
				missing = append(missing, member)
			}
		}
		log.Debugf("%s pending: %s first seen %v ago, still missing from %d of %d %s: %s",
			what, prefix, now.Sub(first).Round(time.Millisecond), len(missing), len(members), kind, strings.Join(missing, ", "))
		p.lateLogged[key] = latePending
	case !all.IsZero() && state != lateComplete:
		var late []string
		for _, member := range members {
			if seen[member].Sub(first) > gcpLateAfter {
				late = append(late, member)
			}
		}
		if len(late) > 0 {
			slices.SortFunc(late, func(a, b string) int { return seen[b].Compare(seen[a]) })
			for i, member := range late {
				late[i] = fmt.Sprintf("%s (+%v)", member, seen[member].Sub(first).Round(time.Millisecond))
			}
			log.Debugf("%s: %s seen by all %d %s; %d came more than %v after the first: %s",
				what, prefix, len(members), kind, len(late), gcpLateAfter, strings.Join(late, ", "))
		}
		p.lateLogged[key] = lateComplete
	}
}

// ReportsFIB is false: GCP exposes no Cloud Router FIB state, only the dynamic routes in the VPC.
func (p *GCPCloudRouterProvider) ReportsFIB() bool { return false }

// Reset forgets the learned route and VPC dynamic route sightings.
func (p *GCPCloudRouterProvider) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ribSeen = sightings{}
	p.tableSeen = sightings{}
	p.watched = map[string]bool{}
	p.lateLogged = map[string]lateState{}
}

// spanOf is span for a set of peers that can change: all is the latest first sighting once each of peers has reported
// prefix, ignoring sightings from other peers. first is still the earliest sighting from any peer.
func (s sightings) spanOf(prefix string, peers []string) (first, all time.Time) {
	first, _ = s.span(prefix, 0)
	for _, peer := range peers {
		at, seen := s[prefix][peer]
		if !seen {
			return first, time.Time{}
		}
		if at.After(all) {
			all = at
		}
	}
	return first, all
}

// sessionRoutes is one BGP session's learned routes in a T1/T1.5 round.
type sessionRoutes struct {
	session  string
	prefixes map[string]bool
	at       time.Time // when the session's own listing returned
}

// listSessions lists the routes learned from each session in parallel, within the API rate limit, and returns the
// answers and the errors in the order they arrived. A session deleted after the status call, e.g. by a BGP peer
// removal, is no longer counted and is neither an answer nor an error.
func (p *GCPCloudRouterProvider) listSessions(ctx context.Context, sessions []string) ([]sessionRoutes, []error) {
	var (
		mu        sync.Mutex
		wg        sync.WaitGroup
		answers   []sessionRoutes
		durations []time.Duration
		errs      []error
	)
	for _, session := range sessions {
		wg.Go(func() {
			if err := p.limiter.Wait(ctx); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			start := time.Now()
			prefixes, err := p.learnedRoutes(ctx, session)
			at := time.Now().UTC()
			if isGCPNotFound(err) {
				p.dropSession(session)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			answers = append(answers, sessionRoutes{session: session, prefixes: prefixes, at: at})
			durations = append(durations, at.Sub(start))
		})
	}
	wg.Wait()
	// The Cloud Router takes its snapshot somewhere within each listing, so this bounds how late a sighting is stamped
	if len(durations) > 0 {
		log.Debugf("T1/T1.5: %d listings took %v to %v", len(durations),
			slices.Min(durations).Round(time.Millisecond), slices.Max(durations).Round(time.Millisecond))
	}
	return answers, errs
}
