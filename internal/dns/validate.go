package dns

import (
	"net/netip"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

const (
	maxCommentLen = 500
	maxTXTLen     = 2048
	minCustomTTL  = 60
	maxCustomTTL  = 86400
)

func IsEditableType(t string) bool {
	switch strings.ToUpper(strings.TrimSpace(t)) {
	case "A", "AAAA", "CNAME", "TXT", "MX", "NS", "CAA", "SRV":
		return true
	default:
		return false
	}
}

func IsProxiableType(t string) bool {
	switch strings.ToUpper(strings.TrimSpace(t)) {
	case "A", "AAAA", "CNAME":
		return true
	default:
		return false
	}
}

func validationError(field, reason, message string) error {
	details := map[string]string{}
	if field != "" {
		details["field"] = field
	}
	if reason != "" {
		details["reason"] = reason
	}
	if len(details) == 0 {
		details = nil
	}
	return apperr.New(400, apperr.CodeValidationError, message, details)
}

func normalizeRecordName(raw, zoneName string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("name", "invalid_name", "记录名称不能为空")
	}
	if strings.ContainsAny(trimmed, " \t\r\n/:\\@") && trimmed != "@" {
		return "", validationError("name", "invalid_name", "记录名称包含非法字符")
	}
	zone := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(zoneName), "."))
	if trimmed == "@" {
		return zone, nil
	}
	hasTrailingDot := strings.HasSuffix(trimmed, ".")
	clean := strings.ToLower(strings.TrimSuffix(trimmed, "."))
	if clean == "" {
		return "", validationError("name", "invalid_name", "记录名称无效")
	}
	var fqdn string
	if clean == zone || strings.HasSuffix(clean, "."+zone) {
		fqdn = clean
	} else if hasTrailingDot {
		return "", validationError("name", "outside_zone", "记录名称不属于当前 Zone")
	} else {
		fqdn = clean + "." + zone
	}
	if len(fqdn) > 253 {
		return "", validationError("name", "invalid_name", "记录名称长度超限")
	}
	labels := strings.Split(fqdn, ".")
	for i, label := range labels {
		if label == "" || len(label) > 63 {
			return "", validationError("name", "invalid_name", "记录名称标签格式无效")
		}
		if label == "*" {
			if i != 0 {
				return "", validationError("name", "invalid_name", "泛域名通配符只能位于最左侧标签")
			}
			continue
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", validationError("name", "invalid_name", "记录名称标签不能以连字符开头或结尾")
		}
		for j := 0; j < len(label); j++ {
			ch := label[j]
			ok := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
			if !ok {
				return "", validationError("name", "invalid_name", "记录名称包含不受支持的字符")
			}
		}
	}
	return fqdn, nil
}

func normalizeHostname(raw, field string, allowRootDot bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError(field, "invalid_hostname", "主机名不能为空")
	}
	if allowRootDot && trimmed == "." {
		return ".", nil
	}
	if strings.ContainsAny(trimmed, " \t\r\n/:\\@") {
		return "", validationError(field, "invalid_hostname", "主机名格式无效")
	}
	clean := strings.ToLower(strings.TrimSuffix(trimmed, "."))
	if clean == "" || len(clean) > 253 {
		return "", validationError(field, "invalid_hostname", "主机名格式无效")
	}
	if _, err := netip.ParseAddr(clean); err == nil {
		return "", validationError(field, "invalid_hostname", "此处需要主机名而非 IP 地址")
	}
	labels := strings.Split(clean, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", validationError(field, "invalid_hostname", "主机名格式无效")
		}
		for j := 0; j < len(label); j++ {
			ch := label[j]
			ok := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
			if !ok {
				return "", validationError(field, "invalid_hostname", "主机名格式无效")
			}
		}
	}
	return clean, nil
}

func validateTTL(ttl int, proxied bool, allowExisting int) (int, error) {
	if ttl != 1 && (ttl < minCustomTTL || ttl > maxCustomTTL) {
		if !(allowExisting > 0 && ttl == allowExisting) {
			return 0, validationError("ttl", "invalid_ttl", "TTL 必须为 1（自动）或 60–86400 秒")
		}
	}
	if proxied {
		return 1, nil
	}
	return ttl, nil
}

func validateComment(comment string) (string, error) {
	if len([]rune(comment)) > maxCommentLen {
		return "", validationError("comment", "invalid_comment", "备注长度不能超过 500 个字符")
	}
	return comment, nil
}

func validateRecordWrite(zoneName string, in cloudflare.DNSRecordWrite, existingTTL int) (cloudflare.DNSRecordWrite, error) {
	typ := strings.ToUpper(strings.TrimSpace(in.Type))
	if !IsEditableType(typ) {
		return cloudflare.DNSRecordWrite{}, validationError("type", "unsupported_record_type", "不支持编辑该记录类型")
	}
	name, err := normalizeRecordName(in.Name, zoneName)
	if err != nil {
		return cloudflare.DNSRecordWrite{}, err
	}
	if in.Proxied && !IsProxiableType(typ) {
		return cloudflare.DNSRecordWrite{}, validationError("proxied", "not_proxiable", "该记录类型不支持 Cloudflare 代理")
	}
	ttl, err := validateTTL(in.TTL, in.Proxied, existingTTL)
	if err != nil {
		return cloudflare.DNSRecordWrite{}, err
	}
	comment, err := validateComment(in.Comment)
	if err != nil {
		return cloudflare.DNSRecordWrite{}, err
	}
	out := cloudflare.DNSRecordWrite{
		Type:    typ,
		Name:    name,
		TTL:     ttl,
		Proxied: in.Proxied,
		Comment: comment,
	}
	switch typ {
	case "A":
		content := strings.TrimSpace(in.Content)
		addr, err := netip.ParseAddr(content)
		if err != nil || !addr.Is4() || addr.Is4In6() {
			return cloudflare.DNSRecordWrite{}, validationError("content", "invalid_ipv4", "A 记录内容必须为有效的 IPv4 地址")
		}
		out.Content = addr.String()
	case "AAAA":
		content := strings.TrimSpace(in.Content)
		addr, err := netip.ParseAddr(content)
		if err != nil || !addr.Is6() || addr.Is4In6() {
			return cloudflare.DNSRecordWrite{}, validationError("content", "invalid_ipv6", "AAAA 记录内容必须为有效的 IPv6 地址")
		}
		out.Content = addr.String()
	case "CNAME", "NS":
		host, err := normalizeHostname(in.Content, "content", false)
		if err != nil {
			return cloudflare.DNSRecordWrite{}, err
		}
		out.Content = host
	case "TXT":
		if in.Content == "" {
			return cloudflare.DNSRecordWrite{}, validationError("content", "invalid_txt", "TXT 记录内容不能为空")
		}
		if len(in.Content) > maxTXTLen {
			return cloudflare.DNSRecordWrite{}, validationError("content", "invalid_txt", "TXT 记录内容长度超限")
		}
		out.Content = in.Content
	case "MX":
		host, err := normalizeHostname(in.Content, "content", false)
		if err != nil {
			return cloudflare.DNSRecordWrite{}, err
		}
		if in.Priority == nil || *in.Priority < 0 || *in.Priority > 65535 {
			return cloudflare.DNSRecordWrite{}, validationError("priority", "invalid_priority", "MX 优先级必须为 0–65535 的整数")
		}
		p := *in.Priority
		out.Content = host
		out.Priority = &p
	case "CAA":
		if in.CAAData == nil {
			return cloudflare.DNSRecordWrite{}, validationError("data", "invalid_caa", "CAA 记录必须提供 flags、tag 与 value")
		}
		if in.CAAData.Flags < 0 || in.CAAData.Flags > 255 {
			return cloudflare.DNSRecordWrite{}, validationError("data.flags", "invalid_caa", "CAA flags 必须为 0–255 的整数")
		}
		tag := strings.TrimSpace(in.CAAData.Tag)
		if tag == "" || len(tag) > 32 {
			return cloudflare.DNSRecordWrite{}, validationError("data.tag", "invalid_caa", "CAA tag 不能为空")
		}
		for i := 0; i < len(tag); i++ {
			ch := tag[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')) {
				return cloudflare.DNSRecordWrite{}, validationError("data.tag", "invalid_caa", "CAA tag 仅允许字母与数字")
			}
		}
		out.CAAData = &cloudflare.CAAData{
			Flags: in.CAAData.Flags,
			Tag:   strings.ToLower(tag),
			Value: strings.TrimSpace(in.CAAData.Value),
		}
	case "SRV":
		if in.SRVData == nil {
			return cloudflare.DNSRecordWrite{}, validationError("data", "invalid_srv", "SRV 记录必须提供 priority、weight、port 与 target")
		}
		if in.SRVData.Priority < 0 || in.SRVData.Priority > 65535 {
			return cloudflare.DNSRecordWrite{}, validationError("data.priority", "invalid_srv", "SRV priority 必须为 0–65535 的整数")
		}
		if in.SRVData.Weight < 0 || in.SRVData.Weight > 65535 {
			return cloudflare.DNSRecordWrite{}, validationError("data.weight", "invalid_srv", "SRV weight 必须为 0–65535 的整数")
		}
		if in.SRVData.Port < 0 || in.SRVData.Port > 65535 {
			return cloudflare.DNSRecordWrite{}, validationError("data.port", "invalid_srv", "SRV port 必须为 0–65535 的整数")
		}
		target, err := normalizeHostname(in.SRVData.Target, "data.target", true)
		if err != nil {
			return cloudflare.DNSRecordWrite{}, err
		}
		out.SRVData = &cloudflare.SRVData{
			Priority: in.SRVData.Priority,
			Weight:   in.SRVData.Weight,
			Port:     in.SRVData.Port,
			Target:   target,
		}
	}
	return out, nil
}

func parseCAADataInput(d *RecordDataInput) (*cloudflare.CAAData, error) {
	if d == nil {
		return nil, validationError("data", "invalid_caa", "CAA 记录必须提供 data")
	}
	if d.Priority != nil || d.Weight != nil || d.Port != nil || d.Target != nil {
		return nil, validationError("data", "invalid_caa", "CAA data 包含无关字段")
	}
	if d.Flags == nil || d.Tag == nil || d.Value == nil {
		return nil, validationError("data", "invalid_caa", "CAA data 必须包含 flags、tag 和 value")
	}
	return &cloudflare.CAAData{Flags: *d.Flags, Tag: *d.Tag, Value: *d.Value}, nil
}

func parseSRVDataInput(d *RecordDataInput) (*cloudflare.SRVData, error) {
	if d == nil {
		return nil, validationError("data", "invalid_srv", "SRV 记录必须提供 data")
	}
	if d.Flags != nil || d.Tag != nil || d.Value != nil {
		return nil, validationError("data", "invalid_srv", "SRV data 包含无关字段")
	}
	if d.Priority == nil || d.Weight == nil || d.Port == nil || d.Target == nil {
		return nil, validationError("data", "invalid_srv", "SRV data 必须包含 priority、weight、port 和 target")
	}
	return &cloudflare.SRVData{
		Priority: *d.Priority,
		Weight:   *d.Weight,
		Port:     *d.Port,
		Target:   *d.Target,
	}, nil
}

func parseExpectedModifiedOn(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, validationError("expected_modified_on", "invalid_timestamp", "expected_modified_on 必须为 RFC 3339 时间字符串")
	}
	return t, nil
}
