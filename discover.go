package main

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cto-up/core-lib/pkg/shared/egress"
)

const (
	findTime      = 6 * time.Second
	maxAutoconfig = 64 << 10
)

// servers are where a mailbox is read and where its emails leave from.
type servers struct{ IMAP, SMTP string }

// provider is a common one. help is where it makes a password for an
// application, or lets one open the mailbox.
type provider struct {
	name    string
	domains []string
	// mx are the ends of the names of the servers that receive its mail.
	mx []string
	servers
	help string
}

const (
	gmail     = "imap.gmail.com"
	microsoft = "outlook.office365.com"
)

var providers = []provider{
	{"Infomaniak", []string{"ik.me", "ikmail.com", "etik.com"}, []string{"infomaniak.ch", "infomaniak.com"}, servers{"mail.infomaniak.com", "mail.infomaniak.com"}, "https://manager.infomaniak.com"},
	{"Google", []string{"gmail.com", "googlemail.com"}, []string{"google.com", "googlemail.com"}, servers{gmail, "smtp.gmail.com"}, "https://myaccount.google.com/apppasswords"},
	{"Microsoft", []string{"outlook.com", "outlook.fr", "hotmail.com", "hotmail.fr", "live.com", "live.fr", "msn.com"}, []string{"outlook.com"}, servers{microsoft, "smtp.office365.com"}, ""},
	{"OVH", nil, []string{"ovh.net"}, servers{"ssl0.ovh.net", "ssl0.ovh.net"}, "https://www.ovh.com/manager"},
	{"Orange", []string{"orange.fr", "wanadoo.fr"}, []string{"orange.fr"}, servers{"imap.orange.fr", "smtp.orange.fr"}, "https://assistance.orange.fr"},
	{"Free", []string{"free.fr"}, []string{"free.fr"}, servers{"imap.free.fr", "smtp.free.fr"}, "https://subscribe.free.fr/login"},
	{"IONOS", nil, []string{"ionos.fr", "1and1.fr"}, servers{"imap.ionos.fr", "smtp.ionos.fr"}, "https://mail.ionos.fr"},
	{"IONOS", nil, []string{"ionos.de", "kundenserver.de", "1und1.de"}, servers{"imap.ionos.de", "smtp.ionos.de"}, "https://mail.ionos.de"},
	{"IONOS", nil, []string{"ionos.co.uk", "1and1.co.uk"}, servers{"imap.ionos.co.uk", "smtp.ionos.co.uk"}, "https://mail.ionos.co.uk"},
	{"IONOS", nil, []string{"ionos.es", "1and1.es"}, servers{"imap.ionos.es", "smtp.ionos.es"}, "https://mail.ionos.es"},
	{"IONOS", nil, []string{"ionos.com", "1and1.com"}, servers{"imap.ionos.com", "smtp.ionos.com"}, "https://mail.ionos.com"},
	{"Fastmail", []string{"fastmail.com", "fastmail.fm"}, []string{"messagingengine.com"}, servers{"imap.fastmail.com", "smtp.fastmail.com"}, "https://app.fastmail.com/settings/security"},
	{"iCloud", []string{"icloud.com", "me.com", "mac.com"}, []string{"icloud.com"}, servers{"imap.mail.me.com", "smtp.mail.me.com"}, "https://account.apple.com"},
	{"Gandi", nil, []string{"gandi.net"}, servers{"mail.gandi.net", "mail.gandi.net"}, "https://admin.gandi.net"},
}

// signInServers are where the mailbox of an account is, by who it signed in at.
var signInServers = map[string]servers{"microsoft": providerAt(microsoft).servers, "google": providerAt(gmail).servers}

// signInScopes are what is asked of each provider: read by IMAP, send by SMTP.
// Google has no smaller scope for either.
var signInScopes = map[string][]string{
	"microsoft": {"https://outlook.office.com/IMAP.AccessAsUser.All", "https://outlook.office.com/SMTP.Send"},
	"google":    {"https://mail.google.com/"},
}

func providerWhere(is func(provider) bool) provider {
	if i := slices.IndexFunc(providers, is); i >= 0 {
		return providers[i]
	}
	return provider{}
}

func providerAt(imap string) provider {
	return providerWhere(func(p provider) bool { return p.IMAP == imap })
}

// keepsCopies are the servers that put what is sent through them in Sent.
func keepsCopies(imap string) bool { return imap == gmail || imap == microsoft }

// names is the part of the resolver used here.
type names interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// find gives the servers of an address: what was typed, a common provider, then
// what its domain says of itself, over https first.
func (x *service) find(ctx context.Context, a account) (servers, error) {
	if a.signedIn() {
		if own := signInServers[a.Account.Provider]; own.IMAP != "" {
			return own, nil
		}
		return servers{}, errOtherServers
	}
	typed := servers{a.IMAPHost, a.SMTPHost}
	if typed.SMTP == "" {
		typed.SMTP = providerAt(typed.IMAP).SMTP
	}
	found := typed
	if found.IMAP == "" || found.SMTP == "" {
		short, cancel := context.WithTimeout(ctx, findTime)
		defer cancel()
		f := x.look(short, strings.ToLower(a.domain()))
		if found.IMAP == "" {
			found.IMAP = f.IMAP
		}
		if found.SMTP == "" {
			found.SMTP = f.SMTP
		}
	}
	switch {
	case found.IMAP == microsoft:
		return found, problem("account",
			"Microsoft does not let an application open a mailbox with a password. Sign in with Microsoft. If that is not offered, use an address of another provider.",
			"Microsoft ne laisse pas une application ouvrir une boîte avec un mot de passe. Connectez-vous avec Microsoft. Si ce n'est pas proposé, utilisez une adresse d'un autre fournisseur.")
	case found.IMAP == "":
		return found, problem("imapHost",
			"Type the name of your mail server: it was not found from your address. Your provider gives it under IMAP.",
			"Tapez le nom de votre serveur de messagerie : il n'a pas été trouvé à partir de votre adresse. Votre fournisseur l'indique sous IMAP.")
	case found.SMTP == "":
		return found, problem("smtpHost",
			"Type the name of the server that sends your emails: it was not found from your address. Your provider gives it under SMTP.",
			"Tapez le nom du serveur qui envoie vos emails : il n'a pas été trouvé à partir de votre adresse. Votre fournisseur l'indique sous SMTP.")
	}
	return found, nil
}

func (x *service) look(ctx context.Context, domain string) servers {
	if p := providerWhere(func(p provider) bool { return slices.Contains(p.domains, domain) }); p.IMAP != "" {
		return p.servers
	}
	if all, err := x.names.LookupMX(ctx, domain); err == nil {
		for _, mx := range all {
			name := strings.ToLower(strings.TrimSuffix(mx.Host, "."))
			if p := providerWhere(func(p provider) bool {
				return slices.ContainsFunc(p.mx, func(end string) bool { return within(name, end) })
			}); p.IMAP != "" {
				return p.servers
			}
		}
	}
	// The address itself is not given: only its domain is needed.
	for _, at := range []string{"https://autoconfig." + domain + "/mail/config-v1.1.xml", "https://" + domain + "/.well-known/autoconfig/mail/config-v1.1.xml"} {
		if s, err := x.autoconfig(ctx, at); err == nil {
			return s
		}
	}
	return x.srv(ctx, domain)
}

func within(name, domain string) bool { return name == domain || strings.HasSuffix(name, "."+domain) }

// srv reads RFC 6186. The answer of a name server proves nothing: a server of
// another domain is left for the person to type.
func (x *service) srv(ctx context.Context, domain string) servers {
	first := func(service string, port uint16) string {
		_, all, err := x.names.LookupSRV(ctx, service, "tcp", domain)
		if err != nil {
			return ""
		}
		for _, r := range all {
			if host := strings.ToLower(strings.TrimSuffix(r.Target, ".")); r.Port == port && within(host, domain) && hostRe.MatchString(host) {
				return host
			}
		}
		return ""
	}
	s := servers{IMAP: first("imaps", 993), SMTP: first("submissions", 465)}
	if s.SMTP == "" {
		s.SMTP = first("submission", 587)
	}
	return s
}

type mailConfig struct {
	Incoming []configServer `xml:"emailProvider>incomingServer"`
	Outgoing []configServer `xml:"emailProvider>outgoingServer"`
}

type configServer struct {
	Type   string `xml:"type,attr"`
	Host   string `xml:"hostname"`
	Port   int    `xml:"port"`
	Socket string `xml:"socketType"`
}

var errNoConfig = errors.New("no configuration of mail there")

func (x *service) autoconfig(ctx context.Context, address string) (servers, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return servers{}, errNoConfig
	}
	res, err := x.web.Do(req)
	if err != nil {
		return servers{}, errNoConfig
	}
	defer func() { _ = res.Body.Close() }()
	var c mailConfig
	if res.StatusCode != http.StatusOK || xml.NewDecoder(io.LimitReader(res.Body, maxAutoconfig)).Decode(&c) != nil {
		return servers{}, errNoConfig
	}
	pick := func(all []configServer, kind string, ports ...int) string {
		for _, s := range all {
			host := strings.ToLower(strings.TrimSpace(s.Host))
			if strings.EqualFold(s.Type, kind) && slices.Contains(ports, s.Port) && !strings.EqualFold(s.Socket, "plain") && len(host) <= maxHost && hostRe.MatchString(host) {
				return host
			}
		}
		return ""
	}
	s := servers{IMAP: pick(c.Incoming, "imap", 993), SMTP: pick(c.Outgoing, "smtp", 465, 587)}
	if s.IMAP == "" {
		return servers{}, errNoConfig
	}
	return s, nil
}

// publicWeb calls https addresses that strangers give: public ones only, also
// after a redirect, without cookies and without saying who asks.
func publicWeb() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: egress.Dialer(false).DialContext, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 8 * time.Second,
			MaxResponseHeaderBytes: 32 << 10, MaxIdleConns: 10, IdleConnTimeout: 20 * time.Second, ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 3 || req.URL.Scheme != "https" {
				return http.ErrUseLastResponse
			}
			req.Header.Del("Referer")
			return nil
		},
	}
}
