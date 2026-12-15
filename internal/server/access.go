package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type access struct {
	email        string
	admin, comfy *oidc.IDTokenVerifier
}

func accessFromEnv() (*access, error) {
	team := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(os.Getenv("CC_ACCESS_TEAM")), "https://"), "/")
	admin, comfy, email := os.Getenv("CC_ACCESS_AUD"), os.Getenv("CC_COMFY_AUD"), strings.TrimSpace(os.Getenv("CC_ACCESS_EMAIL"))
	if team == "" && admin == "" && comfy == "" && email == "" {
		return &access{}, nil
	}
	if !strings.Contains(team, ".") {
		team += ".cloudflareaccess.com"
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9-]+\.cloudflareaccess\.com$`).MatchString(team) ||
		admin == "" || comfy == "" || admin == comfy || email == "" {
		return nil, errors.New("请配置 Cloudflare Access 团队域名、邮箱以及两个独立的应用 AUD")
	}
	issuer := "https://" + team
	ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: 10 * time.Second})
	keys := oidc.NewRemoteKeySet(ctx, issuer+"/cdn-cgi/access/certs")
	verifier := func(aud string) *oidc.IDTokenVerifier {
		return oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: aud, SupportedSigningAlgs: []string{oidc.RS256}})
	}
	return &access{email, verifier(admin), verifier(comfy)}, nil
}

func localHost(addr string) bool {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		addr = host
	}
	return addr == "localhost" || net.ParseIP(addr).IsLoopback()
}

func directLocal(r *http.Request) bool {
	if !localHost(r.RemoteAddr) || !localHost(r.Host) {
		return false
	}
	for _, k := range []string{"Forwarded", "X-Forwarded-Host", "X-Forwarded-For", "X-Real-IP", "Cf-Connecting-Ip", "Cf-Access-Jwt-Assertion"} {
		if r.Header.Get(k) != "" {
			return false
		}
	}
	return true
}

func (a *access) wrap(next http.Handler, comfy bool) http.Handler {
	verifier := a.admin
	if comfy {
		verifier = a.comfy
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Host, r.Host) || (u.Scheme != "https" && !(u.Scheme == "http" && localHost(u.Host))) {
				http.Error(w, "拒绝跨站访问", 403)
				return
			}
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" && (r.Method != "GET" || r.Header.Get("Upgrade") != "") {
			http.Error(w, "拒绝跨站访问", 403)
			return
		}
		if verifier == nil {
			if !directLocal(r) {
				http.Error(w, "远程访问需要配置 Cloudflare Access", 403)
				return
			}
		} else {
			token, err := verifier.Verify(r.Context(), r.Header.Get("Cf-Access-Jwt-Assertion"))
			var claims struct {
				Email string `json:"email"`
			}
			if err != nil || token.Claims(&claims) != nil || !strings.EqualFold(claims.Email, a.email) {
				http.Error(w, "Cloudflare Access 身份验证失败", 403)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
