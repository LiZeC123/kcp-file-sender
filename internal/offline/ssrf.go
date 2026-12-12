package offline

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"
)

// ErrBlocked 表示目标地址不是公网地址（SSRF 防护）。
var ErrBlocked = errors.New("目标地址被禁止：只允许访问公网地址")

var blockedNets = mustParseCIDRs(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
	"2001:db8::/32",
)

func mustParseCIDRs(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, s := range cidrs {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			panic("非法 CIDR: " + s)
		}
		out = append(out, n)
	}
	return out
}

// isPublicIP 判断地址是否属于允许访问的公网范围。
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return false
		}
	}
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast())
}

// validateURL 只放行 http/https，且不允许带账号信息。
func validateURL(u *url.URL) error {
	if u == nil {
		return errors.New("URL 为空")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("只支持 http/https，收到 %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("URL 缺少主机")
	}
	if u.User != nil {
		return errors.New("URL 不允许携带账号信息")
	}
	if len(u.String()) > 4096 {
		return errors.New("URL 过长")
	}
	return nil
}

// checkHost 解析域名并确认所有结果都是公网地址。
func checkHost(ctx context.Context, host string, allowPrivate bool) error {
	if allowPrivate {
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("域名解析失败: %w", err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("域名 %q 无解析结果", host)
	}
	for _, addr := range ips {
		if !isPublicIP(addr.IP) {
			return fmt.Errorf("%w: %s -> %s", ErrBlocked, host, addr.IP)
		}
	}
	return nil
}

// safeDialer 在拨号前再次解析并校验，直接连到已校验的 IP，
// 避免「解析时是公网地址、连接时变成内网地址」的 DNS rebinding。
type safeDialer struct {
	dialer       *net.Dialer
	allowPrivate bool
}

func (d *safeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("域名解析失败: %w", err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("域名 %q 无解析结果", host)
	}
	if !d.allowPrivate {
		for _, a := range ips {
			if !isPublicIP(a.IP) {
				return nil, fmt.Errorf("%w: %s -> %s", ErrBlocked, host, a.IP)
			}
		}
	}
	return d.dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
}

func newSafeDialer(allowPrivate bool) *safeDialer {
	return &safeDialer{
		dialer: &net.Dialer{
			Timeout:   httpDialTimeout,
			KeepAlive: 30 * time.Second,
		},
		allowPrivate: allowPrivate,
	}
}
