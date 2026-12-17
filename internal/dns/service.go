package dns

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/clock"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

type Options struct {
	Enter func() (func(), bool)
}

type Service struct {
	db    *sql.DB
	creds *cloudflare.Credentials
	enter func() (func(), bool)
}

func New(db *sql.DB, creds *cloudflare.Credentials, opts Options) *Service {
	return &Service{db: db, creds: creds, enter: opts.Enter}
}

func (s *Service) enterWrite() (func(), error) {
	if s.enter == nil {
		return func() {}, nil
	}
	release, ok := s.enter()
	if !ok {
		return nil, apperr.New(409, apperr.CodeConflict, "系统正在执行更新或恢复，暂时禁止修改 DNS 记录", map[string]string{"reason": "system_busy"})
	}
	return release, nil
}

func mapProviderError(err error, notFoundResource string) error {
	if err == nil {
		return nil
	}
	var appErr *apperr.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	var cfErr *cloudflare.Error
	if errors.As(err, &cfErr) {
		switch {
		case cfErr.Denied():
			return apperr.New(502, apperr.CodeCloudflareAPIFailed, "Cloudflare 凭据已停用或缺少所需权限", map[string]any{
				"provider": "cloudflare",
				"reason":   "credential_denied",
			})
		case cfErr.NotFound():
			if notFoundResource == "" {
				notFoundResource = "dns_record"
			}
			return apperr.New(404, apperr.CodeNotFound, "目标 DNS 资源不存在", map[string]any{"resource": notFoundResource})
		case cfErr.RateLimited():
			details := map[string]any{"provider": "cloudflare"}
			if !cfErr.RetryAfter.IsZero() {
				details["retry_after"] = cfErr.RetryAfter.In(clock.Location()).Format(time.RFC3339)
			}
			return apperr.New(429, apperr.CodeRateLimited, "Cloudflare 请求频率受限，请稍后重试", details)
		case cfErr.Conflict():
			return apperr.New(409, apperr.CodeConflict, "DNS 记录与现有解析冲突或已存在重复记录", map[string]any{
				"provider": "cloudflare",
				"reason":   "record_conflict",
			})
		case cfErr.Rejected():
			return apperr.New(400, apperr.CodeValidationError, "Cloudflare 拒绝了该 DNS 记录参数，请核对输入", map[string]any{
				"provider": "cloudflare",
				"reason":   "provider_rejected",
			})
		default:
			return apperr.New(502, apperr.CodeCloudflareAPIFailed, "Cloudflare API 暂不可用，请稍后重试", map[string]any{
				"provider": "cloudflare",
				"reason":   "provider_unavailable",
			})
		}
	}
	return apperr.New(502, apperr.CodeCloudflareAPIFailed, "Cloudflare API 暂不可用，请稍后重试", map[string]any{
		"provider": "cloudflare",
		"reason":   "provider_unavailable",
	})
}

func (s *Service) resolveZone(ctx context.Context, client *cloudflare.Client, zoneID string) (cloudflare.Zone, error) {
	if !cloudflare.ValidIdentifier(zoneID) {
		return cloudflare.Zone{}, validationError("zone_id", "invalid_zone_id", "Zone ID 格式无效")
	}
	zones, err := client.Zones(ctx)
	if err != nil {
		return cloudflare.Zone{}, mapProviderError(err, "zone")
	}
	for _, z := range zones {
		if z.ID == zoneID {
			return z, nil
		}
	}
	return cloudflare.Zone{}, apperr.New(404, apperr.CodeNotFound, "该凭据下未找到指定 Zone", map[string]any{"resource": "zone", "id": zoneID})
}

type challengeProtector struct {
	ids          map[string]struct{}
	unknownNames map[string]struct{}
	operations   map[string][]string
}

func (p challengeProtector) isProtected(r cloudflare.DNSRecord) bool {
	if _, ok := p.ids[r.ID]; ok {
		return true
	}
	if strings.ToUpper(r.Type) != "TXT" {
		return false
	}
	name := strings.ToLower(strings.TrimSuffix(r.Name, "."))
	if ops, ok := p.operations[name]; ok && r.Comment != "" && slices.Contains(ops, r.Comment) {
		return true
	}
	_, unknown := p.unknownNames[name]
	return unknown
}

func (s *Service) loadProtector(ctx context.Context, zoneID string) (challengeProtector, error) {
	p := challengeProtector{
		ids:          map[string]struct{}{},
		unknownNames: map[string]struct{}{},
		operations:   map[string][]string{},
	}
	if s.db == nil {
		return p, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(record_id,''), LOWER(txt_name), data_json FROM certificate_challenges WHERE zone_id=? AND status NOT IN ('completed','failed')`, zoneID)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var recordID, txtName string
		var raw []byte
		if err := rows.Scan(&recordID, &txtName, &raw); err != nil {
			return p, err
		}
		txtName = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(txtName)), ".")
		if recordID != "" {
			p.ids[recordID] = struct{}{}
		}
		var data struct {
			Operation string `json:"operation"`
		}
		_ = json.Unmarshal(raw, &data)
		if txtName != "" {
			if data.Operation != "" {
				p.operations[txtName] = append(p.operations[txtName], data.Operation)
			}
			if recordID == "" {
				p.unknownNames[txtName] = struct{}{}
			}
		}
	}
	return p, rows.Err()
}

func formatTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.In(clock.Location()).Format(time.RFC3339)
	return &s
}

func toRecord(zone cloudflare.Zone, r cloudflare.DNSRecord, protector challengeProtector) Record {
	protected := protector.isProtected(r)
	rec := Record{
		ID:         r.ID,
		ZoneID:     zone.ID,
		ZoneName:   zone.Name,
		Type:       r.Type,
		Name:       r.Name,
		Content:    r.Content,
		TTL:        r.TTL,
		Proxied:    r.Proxied,
		Proxiable:  r.Proxiable,
		Priority:   r.Priority,
		Comment:    r.Comment,
		Editable:   IsEditableType(r.Type) && !protected,
		Protected:  protected,
		CreatedOn:  formatTime(r.CreatedOn),
		ModifiedOn: formatTime(r.ModifiedOn),
	}
	if protected {
		rec.ProtectedReason = ProtectedReasonACMEChallenge
	}
	switch r.Type {
	case "CAA":
		if r.CAAData != nil {
			rec.Data = r.CAAData
		}
	case "SRV":
		if r.SRVData != nil {
			rec.Data = r.SRVData
		}
	}
	return rec
}

func (s *Service) ListRecords(ctx context.Context, credID, zoneID string, filter ListFilter) (ListResult, error) {
	if strings.TrimSpace(credID) == "" {
		return ListResult{}, validationError("credential_id", "invalid_credential_id", "凭据 ID 不能为空")
	}
	filterType := strings.ToUpper(strings.TrimSpace(filter.Type))
	if filterType != "" {
		if len(filterType) > 16 {
			return ListResult{}, validationError("type", "invalid_type", "记录类型筛选参数无效")
		}
		for i := 0; i < len(filterType); i++ {
			ch := filterType[i]
			if !((ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')) {
				return ListResult{}, validationError("type", "invalid_type", "记录类型筛选参数无效")
			}
		}
	}
	client, _, err := s.creds.OpenClient(ctx, credID)
	if err != nil {
		return ListResult{}, mapProviderError(err, "credential")
	}
	zone, err := s.resolveZone(ctx, client, zoneID)
	if err != nil {
		return ListResult{}, err
	}
	rawRecords, err := client.ListDNSRecords(ctx, zone.ID)
	if err != nil {
		return ListResult{}, mapProviderError(err, "dns_record")
	}
	protector, err := s.loadProtector(ctx, zone.ID)
	if err != nil {
		return ListResult{}, err
	}
	q := strings.ToLower(strings.TrimSpace(filter.Q))
	records := make([]Record, 0, len(rawRecords))
	for _, item := range rawRecords {
		rec := toRecord(zone, item, protector)
		if filterType != "" && rec.Type != filterType {
			continue
		}
		if q != "" {
			if !strings.Contains(strings.ToLower(rec.Name), q) &&
				!strings.Contains(strings.ToLower(rec.Content), q) &&
				!strings.Contains(strings.ToLower(rec.Comment), q) {
				continue
			}
		}
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Name != records[j].Name {
			return records[i].Name < records[j].Name
		}
		if records[i].Type != records[j].Type {
			return records[i].Type < records[j].Type
		}
		return records[i].ID < records[j].ID
	})
	return ListResult{Records: records, Zone: zone}, nil
}

func (s *Service) CreateRecord(ctx context.Context, credID, zoneID string, in CreateInput) (Record, error) {
	release, err := s.enterWrite()
	if err != nil {
		return Record{}, err
	}
	defer release()

	typ := strings.ToUpper(strings.TrimSpace(in.Type))
	if !IsEditableType(typ) {
		return Record{}, validationError("type", "unsupported_record_type", "不支持创建该记录类型")
	}
	ttl := 1
	if in.TTL != nil {
		ttl = *in.TTL
	}
	proxied := false
	if in.Proxied != nil {
		proxied = *in.Proxied
	}
	write := cloudflare.DNSRecordWrite{
		Type:     typ,
		Name:     in.Name,
		Content:  in.Content,
		TTL:      ttl,
		Proxied:  proxied,
		Priority: in.Priority,
		Comment:  in.Comment,
	}
	switch typ {
	case "CAA":
		if in.Content != "" || in.Priority != nil {
			return Record{}, validationError("body", "invalid_caa", "CAA 记录请通过 data 提供 flags、tag 与 value")
		}
		caa, err := parseCAADataInput(in.Data)
		if err != nil {
			return Record{}, err
		}
		write.CAAData = caa
	case "SRV":
		if in.Content != "" || in.Priority != nil {
			return Record{}, validationError("body", "invalid_srv", "SRV 记录请通过 data 提供 priority、weight、port 与 target")
		}
		srv, err := parseSRVDataInput(in.Data)
		if err != nil {
			return Record{}, err
		}
		write.SRVData = srv
	default:
		if in.Data != nil {
			return Record{}, validationError("data", "unexpected_data", "该记录类型不支持 data 字段")
		}
		if typ != "MX" && in.Priority != nil {
			return Record{}, validationError("priority", "unexpected_priority", "仅 MX 记录支持 priority 字段")
		}
	}

	client, rev, err := s.creds.OpenClient(ctx, credID)
	if err != nil {
		return Record{}, mapProviderError(err, "credential")
	}
	zone, err := s.resolveZone(ctx, client, zoneID)
	if err != nil {
		return Record{}, err
	}
	validated, err := validateRecordWrite(zone.Name, write, 0)
	if err != nil {
		return Record{}, err
	}
	created, err := client.CreateDNSRecord(ctx, zone.ID, validated)
	if err != nil {
		return Record{}, mapProviderError(err, "dns_record")
	}
	_ = s.creds.ConfirmWrite(ctx, credID, rev)
	protector, err := s.loadProtector(ctx, zone.ID)
	if err != nil {
		return Record{}, err
	}
	return toRecord(zone, created, protector), nil
}

func checkExpectedModifiedOn(expected *string, actual *time.Time) error {
	if expected == nil {
		return nil
	}
	want, err := parseExpectedModifiedOn(*expected)
	if err != nil {
		return err
	}
	if actual == nil || !actual.Truncate(time.Second).Equal(want.Truncate(time.Second)) {
		return apperr.New(409, apperr.CodeConflict, "DNS 记录已被其他操作修改，请刷新后重试", map[string]string{"reason": "record_changed"})
	}
	return nil
}

func (s *Service) PatchRecord(ctx context.Context, credID, zoneID, recordID string, in PatchInput) (Record, error) {
	release, err := s.enterWrite()
	if err != nil {
		return Record{}, err
	}
	defer release()

	if !cloudflare.ValidIdentifier(recordID) {
		return Record{}, validationError("record_id", "invalid_record_id", "DNS 记录 ID 格式无效")
	}
	if in.Type == nil && in.Name == nil && in.Content == nil && in.TTL == nil && in.Proxied == nil && in.Priority == nil && in.Data == nil && in.Comment == nil {
		return Record{}, validationError("body", "empty_patch", "至少需要提供一个要修改的字段")
	}
	if in.ExpectedModifiedOn != nil {
		if _, err := parseExpectedModifiedOn(*in.ExpectedModifiedOn); err != nil {
			return Record{}, err
		}
	}

	client, rev, err := s.creds.OpenClient(ctx, credID)
	if err != nil {
		return Record{}, mapProviderError(err, "credential")
	}
	zone, err := s.resolveZone(ctx, client, zoneID)
	if err != nil {
		return Record{}, err
	}
	current, err := client.GetDNSRecord(ctx, zone.ID, recordID)
	if err != nil {
		return Record{}, mapProviderError(err, "dns_record")
	}
	protector, err := s.loadProtector(ctx, zone.ID)
	if err != nil {
		return Record{}, err
	}
	if protector.isProtected(current) {
		return Record{}, apperr.New(409, apperr.CodeConflict, "该记录正在用于证书 DNS 验证，禁止修改", map[string]string{"reason": ProtectedReasonACMEChallenge})
	}
	if !IsEditableType(current.Type) {
		return Record{}, validationError("type", "unsupported_record_type", "该记录类型仅支持只读查看，禁止修改")
	}
	if err := checkExpectedModifiedOn(in.ExpectedModifiedOn, current.ModifiedOn); err != nil {
		return Record{}, err
	}
	if in.Type != nil && strings.ToUpper(strings.TrimSpace(*in.Type)) != current.Type {
		return Record{}, validationError("type", "type_immutable", "不支持修改已有 DNS 记录的类型")
	}

	write := cloudflare.DNSRecordWrite{
		Type:     current.Type,
		Name:     current.Name,
		Content:  current.Content,
		TTL:      current.TTL,
		Proxied:  current.Proxied,
		Priority: current.Priority,
		CAAData:  current.CAAData,
		SRVData:  current.SRVData,
		Comment:  current.Comment,
	}
	if in.Name != nil {
		write.Name = *in.Name
	}
	if in.Content != nil {
		if current.Type == "CAA" || current.Type == "SRV" {
			return Record{}, validationError("content", "invalid_field", "该记录类型请通过 data 修改内容")
		}
		write.Content = *in.Content
	}
	if in.TTL != nil {
		write.TTL = *in.TTL
	}
	if in.Proxied != nil {
		write.Proxied = *in.Proxied
		if write.Proxied && (!IsProxiableType(current.Type) || !current.Proxiable) {
			return Record{}, validationError("proxied", "not_proxiable", "该记录不允许开启 Cloudflare 代理")
		}
	}
	if in.Comment != nil {
		write.Comment = *in.Comment
	}
	if in.Priority != nil {
		if current.Type != "MX" {
			return Record{}, validationError("priority", "unexpected_priority", "仅 MX 记录支持 priority 字段")
		}
		p := *in.Priority
		write.Priority = &p
	}
	if in.Data != nil {
		switch current.Type {
		case "CAA":
			caa, err := parseCAADataInput(in.Data)
			if err != nil {
				return Record{}, err
			}
			write.CAAData = caa
		case "SRV":
			srv, err := parseSRVDataInput(in.Data)
			if err != nil {
				return Record{}, err
			}
			write.SRVData = srv
		default:
			return Record{}, validationError("data", "unexpected_data", "该记录类型不支持 data 字段")
		}
	}

	existingTTL := 0
	if in.TTL == nil {
		existingTTL = current.TTL
	}
	validated, err := validateRecordWrite(zone.Name, write, existingTTL)
	if err != nil {
		return Record{}, err
	}
	updated, err := client.UpdateDNSRecord(ctx, zone.ID, recordID, validated)
	if err != nil {
		return Record{}, mapProviderError(err, "dns_record")
	}
	_ = s.creds.ConfirmWrite(ctx, credID, rev)
	return toRecord(zone, updated, protector), nil
}

func (s *Service) DeleteRecord(ctx context.Context, credID, zoneID, recordID, expectedModifiedOn string) error {
	release, err := s.enterWrite()
	if err != nil {
		return err
	}
	defer release()

	if !cloudflare.ValidIdentifier(recordID) {
		return validationError("record_id", "invalid_record_id", "DNS 记录 ID 格式无效")
	}
	var expectedPtr *string
	if strings.TrimSpace(expectedModifiedOn) != "" {
		if _, err := parseExpectedModifiedOn(expectedModifiedOn); err != nil {
			return err
		}
		v := strings.TrimSpace(expectedModifiedOn)
		expectedPtr = &v
	}

	client, rev, err := s.creds.OpenClient(ctx, credID)
	if err != nil {
		return mapProviderError(err, "credential")
	}
	zone, err := s.resolveZone(ctx, client, zoneID)
	if err != nil {
		return err
	}
	current, err := client.GetDNSRecord(ctx, zone.ID, recordID)
	if err != nil {
		return mapProviderError(err, "dns_record")
	}
	protector, err := s.loadProtector(ctx, zone.ID)
	if err != nil {
		return err
	}
	if protector.isProtected(current) {
		return apperr.New(409, apperr.CodeConflict, "该记录正在用于证书 DNS 验证，禁止删除", map[string]string{"reason": ProtectedReasonACMEChallenge})
	}
	if !IsEditableType(current.Type) {
		return validationError("type", "unsupported_record_type", "该记录类型仅支持只读查看，禁止删除")
	}
	if err := checkExpectedModifiedOn(expectedPtr, current.ModifiedOn); err != nil {
		return err
	}
	if err := client.DeleteDNSRecord(ctx, zone.ID, recordID); err != nil {
		return mapProviderError(err, "dns_record")
	}
	_ = s.creds.ConfirmWrite(ctx, credID, rev)
	return nil
}
