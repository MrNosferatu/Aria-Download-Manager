package app

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OwnAgent is the name the manager gives a site that refuses the browser's.
const OwnAgent = "AriaDownloadManager/" + Version

// agentTTL: how long a site's answer about the browser's name is believed.
const agentTTL = time.Hour

// agentWait: how long adding a download waits for that answer, all tries together.
const agentWait = 6 * time.Second

// agentBook remembers which hosts refuse a download tool that carries the
// browser's User-Agent. Some answer 403 to it and ask tools to say what they
// are; most others expect the browser that found the link, so its name is
// still what is sent first.
type agentBook struct {
	mu    sync.Mutex
	hosts map[string]agentAnswer
}

type agentAnswer struct {
	refused bool
	at      time.Time
}

func (b *agentBook) note(host string, refused bool) {
	if host == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hosts == nil {
		b.hosts = map[string]agentAnswer{}
	}
	for h, a := range b.hosts {
		if time.Since(a.at) > agentTTL {
			delete(b.hosts, h)
		}
	}
	b.hosts[host] = agentAnswer{refused: refused, at: time.Now()}
}

// answer: whether the host refuses the browser's name, and whether it is known.
func (b *agentBook) answer(host string) (refused, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a, has := b.hosts[host]
	if !has || time.Since(a.at) > agentTTL {
		return false, false
	}
	return a.refused, true
}

func browserAgent(ua string) bool { return strings.HasPrefix(ua, "Mozilla/") }

func linkHost(link string) string {
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.ToLower(u.Host)
}

// agentFor is the User-Agent to download these links with: the browser's, or
// the manager's own where the site refuses a tool that calls itself a browser.
// A host not seen lately is asked first (the extension's probe usually has).
func (a *App) agentFor(ctx context.Context, uris []string, headers map[string]string, ua *string, choice string) *string {
	if !browserAgent(deref(ua)) {
		return ua
	}
	for _, uri := range uris {
		host := linkHost(uri)
		if host == "" {
			continue
		}
		if _, known := a.agents.answer(host); !known {
			ask := map[string]string{}
			for k, v := range headers {
				ask[k] = v
			}
			ask["User-Agent"] = *ua
			proxy := ""
			if a.Vpn.Wants(uri, choice) {
				proxy = a.Vpn.ProxyURL()
			}
			short, cancel := context.WithTimeout(ctx, agentWait)
			a.probeLink(short, uri, ask, agentWait.Seconds(), proxy)
			cancel()
		}
		if refused, _ := a.agents.answer(host); refused {
			own := OwnAgent
			return &own
		}
		return ua // one batch is one host's links
	}
	return ua
}
