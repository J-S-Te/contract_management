package application

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/j-s-te/contract-management/internal/apperrors"
	"github.com/j-s-te/contract-management/internal/auditctx"
	"github.com/j-s-te/contract-management/internal/businessclock"
	"github.com/j-s-te/contract-management/internal/docx"
	"github.com/j-s-te/contract-management/internal/domain/approval"
	"github.com/j-s-te/contract-management/internal/domain/contract"
	contracttemplate "github.com/j-s-te/contract-management/internal/domain/template"
	"github.com/j-s-te/contract-management/internal/workflows"
	"github.com/oklog/ulid/v2"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

type Principal struct {
	// Subject 是签发者原生 OIDC 主体（Keycloak 用户 ID）。UserID 和
	// IdentityID 仍为业务归属及审计规则使用的
	// 平台身份 ID。
	Subject                                string
	TenantID, UserID, IdentityID, PersonID string
	DisplayName, UserName, Email           string
	Roles                                  []string
	Permissions                            map[string]bool
	DataScopes                             []DataScope
	PermissionScopes                       map[string]contract.ScopeFilter
	AuthorizationRevision                  uint64
	CatalogVersion                         string
}

func (p Principal) Has(permission string) bool { return p.Permissions[permission] }

type DataScope struct {
	RoleCode        string `json:"role_code"`
	ScopeType       string `json:"scope_type"`
	ScopeID         string `json:"scope_id"`
	EnvironmentCode string `json:"environment_code"`
}

func (p Principal) Scope(permission string) (contract.ScopeFilter, bool) {
	if !p.Has(permission) {
		return contract.ScopeFilter{}, false
	}
	filter, ok := p.PermissionScopes[permission]
	if !ok {
		return contract.ScopeFilter{}, false
	}
	filter.TenantID = p.TenantID
	filter.IdentityID = p.IdentityID
	return filter, filter.AllowAll || filter.AllowSelf || len(filter.OrganizationIDs) > 0 || len(filter.ProjectIDs) > 0
}

// DocumentAccessRecorder 记录敏感文档访问（下载/预览）。
// 由仓储层实现；缺失实现时调用方必须视为"无法建立审计依据"。
type DocumentAccessRecorder interface {
	RecordDocumentAccess(ctx context.Context, tenantID, contractID, documentKind, actorID string) error
}

type Repository interface {
	GetContract(context.Context, string, string) (contract.Contract, error)
	ListContracts(context.Context, string, string, string, string, int) ([]contract.Contract, error)
	ListApprovedContracts(context.Context, string, int) ([]contract.Contract, error)
	ListApprovedContractReferences(context.Context, string, string, string, int) ([]contract.Contract, error)
	SaveStampedDocument(context.Context, string, contract.StampedDocumentUpload) (contract.StampedDocument, error)
	GetStampedDocument(context.Context, string, string) (contract.StampedDocument, error)
	ListSigningRecords(context.Context, string, int) ([]contract.SigningRecord, error)
	GetSigningRecord(context.Context, string, string) (contract.SigningRecord, error)
	SaveSigningShipment(context.Context, string, string, string, contract.SigningShipment) error
	MarkSigningReceived(context.Context, string, string, string) error
	RecordSigningReminder(context.Context, string, string, string) error
	ConfirmSigning(context.Context, string, string, string, contract.SigningConfirmation) error
	ListContractLifecycle(context.Context, string, string) ([]contract.LifecycleEvent, error)
	ContractDashboard(context.Context, string, string, time.Time, int) (contract.Dashboard, error)
	CreateContract(context.Context, contract.Contract, string) error
	TransitionDirect(context.Context, string, string, uint64, contract.Status, string, string, string) error
	ListEnabledRules(context.Context, string) ([]approval.Rule, error)
	ListRules(context.Context, string) ([]approval.Rule, error)
	CreateRule(context.Context, approval.Rule, string) error
	UpdateRule(context.Context, approval.Rule, string) error
	DeleteRule(context.Context, string, string, uint64) error
	GetApprovalMeta(context.Context, string, string) (approval.Meta, error)
	// GetApprovalSnapshot 返回审批发起时的不可变合同快照；旧审批没有快照时 found=false。
	GetApprovalSnapshot(context.Context, string, string) (contract.Contract, bool, error)
	ListApprovalActions(context.Context, string, string) ([]approval.Action, error)
	ListApprovals(context.Context, string, string, int, ...approval.ListFilter) ([]approval.Summary, error)
	ListTasks(context.Context, string, string, int, ...approval.ListFilter) ([]approval.Task, error)
}

type PersonnelDirectory interface {
	ListEligibleUsers(context.Context, Principal, []string) ([]UserReference, error)
}

// ApprovalRecoveryStore 是管理端“工作流执行故障收口”所需的最小持久化能力。
// CompleteApproval 必须是幂等的；恢复流程只在工作流已停止时调用。
type ApprovalRecoveryStore interface {
	GetApprovalRuntimeState(context.Context, string, string) (workflows.ApprovalState, bool, error)
	CompleteApproval(context.Context, workflows.CompleteApprovalActivityInput) error
}

type ScopedRepository interface {
	GetContractScoped(context.Context, contract.ScopeFilter, string) (contract.Contract, error)
	ListContractsScoped(context.Context, contract.ScopeFilter, string, string, int) ([]contract.Contract, error)
	ListApprovedContractsScoped(context.Context, contract.ScopeFilter, int) ([]contract.Contract, error)
	ListApprovedContractReferencesScoped(context.Context, contract.ScopeFilter, string, string, int) ([]contract.Contract, error)
	ListSigningRecordsScoped(context.Context, contract.ScopeFilter, contract.SigningRecordQuery) (contract.SigningRecordPage, error)
	GetSigningRecordScoped(context.Context, contract.ScopeFilter, string) (contract.SigningRecord, error)
	ContractDashboardScoped(context.Context, contract.ScopeFilter, time.Time, int) (contract.Dashboard, error)
}

// ContractPageRepository 由能在服务端完成“数据范围 + 关键字 + 状态 + 类型”筛选、
// 统计总数并分页的仓储实现（MySQL 仓储实现了它）。
// 用可选能力接口而不是扩展 Repository/ScopedRepository，是为了不破坏既有实现和
// 测试替身的方法签名；未实现时 ListContractsPage 回退到旧方法并在内存里补齐语义。
type ContractPageRepository interface {
	ListContractsPageScoped(context.Context, contract.ScopeFilter, contract.ContractListQuery) (contract.ContractPage, error)
}

type Service struct {
	ExternalPDFEnabled           bool
	ContractImportHistoryEnabled bool
	// ContractImportAutoApproveHistorical 是历史导入自动审批的能力开关
	//（CONTRACT_IMPORT_AUTO_APPROVE_HISTORICAL，默认 false）。开启后接口与前端
	// 才可读写租户级运行开关（con_import_auto_approve_setting，默认关闭）；
	// env 能力开启且租户开关为真时，历史开立行在 CRM 客户/商机开立成功后由系统
	// 自动确认并按清单声明状态归档，跳过人工会签；关闭时逐字节保持既有行为。
	ContractImportAutoApproveHistorical bool
	ContractImportConfirmationRoles     []string
	ImportReportReadConfigured          bool
	ImportProject                       *ImportTargetTransport
	ImportFinance                       *ImportTargetTransport
	ImportReport                        *ImportTargetTransport
	ImportOwners                        interface {
		ResolveOwner(context.Context, string, string) (UserReference, error)
	}
	ContractImportEnabled    bool
	ContractImportMaxItems   int
	ContractImportStagingTTL time.Duration
	ImportActorResolver      func(context.Context, []byte, string, string) (Principal, error)
	LicenseGate              LicenseChecker
	Repo                     Repository
	Templates                TemplateRepository
	Temporal                 client.Client
	TaskQueue                string
	NodeTimeout              time.Duration
	ReminderInterval         time.Duration
	Personnel                PersonnelDirectory
	OpportunityLinkNotifier  OpportunityLinkNotifier
	StampedFileGateway       StampedFileGateway
	StampedFileMode          string
	StampedFileApplicationID string
	DetectionCategories      DetectionCategoryDirectory
	CRMContractReferences    CRMContractReferenceDirectory
	// CRMProvision* 是历史导入自动开立 CRM 的注入点（设计定稿 3.2/3.3）：
	// 客户链路与商机链路各用平台专用凭据（一用途一 client 一 scope），
	// 销售姓名经平台负责人目录解析。开关关闭时三者均为 nil；
	// 开启时由 main 调用 ConfigureCRMProvision 保证全部非 nil。
	CRMProvisionCustomerClient    CRMProvisionCustomerClient
	CRMProvisionOpportunityClient CRMProvisionOpportunityClient
	CRMProvisionOwnerDirectory    CRMProvisionOwnerDirectory
	ContractSources               *ContractSourceOptions
	// ContractFinancialChangeEnabled 是受控“合同财务变更”入口开关
	// （CONTRACT_FINANCIAL_CHANGE_ENABLED，默认 false）。关闭时写用例直接拒绝，
	// 开启后仍需 contract.edit 权限、已审批且无在途审批的合同、审计留痕。
	ContractFinancialChangeEnabled bool
	// HandoverFreeze 在写路径上阻止把新责任分配给交接中的用户。
	HandoverFreeze HandoverFreezeChecker
}

// StampedFileGateway 上传并绑定盖章合同；跨系统提交失败时旧 BLOB 仍可回退读取。
type StampedFileGateway interface {
	Upload(context.Context, string, string, string, string, string, io.Reader) (string, error)
	Bind(context.Context, string, string, string, string, string, string) error
	Download(context.Context, string) ([]byte, error)
}

// StampedDocumentGatewayStateRepository 持久化跨系统上传状态，供失败重试和运维对账使用。
type StampedDocumentGatewayStateRepository interface {
	// version 与 contentSHA256 共同限定回写目标：并发上传时旧请求不得把
	// READY/FAILED 写到新版本行上。
	MarkStampedDocumentGatewayPending(context.Context, string, string, uint64, string) error
	MarkStampedDocumentGatewayResult(context.Context, string, string, uint64, string, string, string) error
}

type SourceFileGatewayStateRepository interface {
	MarkContractSourceGatewayResult(context.Context, string, string, string, string, string) error
	MarkTemplateGatewayResult(context.Context, string, string, string, string, string) error
}

type OpportunityLinkNotifier interface {
	NotifyOpportunityLink(context.Context, OpportunityIntake) error
}

func (s *Service) ListApprovedContracts(ctx context.Context, actor Principal, limit int) ([]contract.Contract, error) {
	filter, ok := s.contractScope(actor, "contract.approved.read")
	if !ok {
		return nil, ErrForbidden
	}
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		return scoped.ListApprovedContractsScoped(ctx, filter, limit)
	}
	items, err := s.Repo.ListApprovedContracts(ctx, actor.TenantID, limit)
	return filterContracts(items, filter), err
}

// ListApprovedContractReferences 是按 ID 稳定排序的集成数据流，
// 用于将合同管理与项目管理中已持久化的项目
// 对账。游标避免 UI 列表 200 行上限，并限制每次跨
// 服务请求规模。keyword 非空时按合同编号、标题、客户名做字面量模糊匹配，
// 使项目建项选择器可以跨分页搜索而不是静默截断。
func (s *Service) ListApprovedContractReferences(ctx context.Context, actor Principal, keyword, afterID string, limit int) ([]contract.Contract, error) {
	filter, ok := s.contractScope(actor, "contract.approved.read")
	if !ok {
		return nil, ErrForbidden
	}
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		return scoped.ListApprovedContractReferencesScoped(ctx, filter, keyword, afterID, limit)
	}
	if !filter.AllowAll {
		return nil, ErrForbidden
	}
	return s.Repo.ListApprovedContractReferences(ctx, actor.TenantID, keyword, afterID, limit)
}

// GetApprovedContract 按授权范围读取普通已批准合同，排除历史及未知来源。
// 参数：ctx为上下文，actor为可信主体，id为合同ID，permission为所需读取权限。
// 返回值：可见合同或权限、不存在、状态与存储错误。
func (s *Service) GetApprovedContract(ctx context.Context, actor Principal, id, permission string) (contract.Contract, error) {
	filter, ok := s.contractScope(actor, permission)
	if !ok {
		return contract.Contract{}, ErrForbidden
	}
	found, err := s.getContractScoped(ctx, filter, id)
	if err != nil {
		return found, err
	}
	if !contract.OperationalOrigin(found) || !found.Status.ApprovalPassed() {
		return contract.Contract{}, ErrForbidden
	}
	return found, nil
}

// SaveStampedDocument 上传盖章文件；每次上传都会形成新的不可变版本。
// expectedVersion 为操作者打开/核验的版本，0 表示兼容旧客户端由服务端取当前版本。
func (s *Service) SaveStampedDocument(ctx context.Context, actor Principal, id, filename string, document []byte, expectedVersion uint64) (contract.StampedDocument, error) {
	return s.saveStampedDocument(ctx, actor, id, filename, document, expectedVersion, "")
}

// ReplaceStampedDocument 用途：以原因和修订号受控更换正式文件并重新人工核验。
// 参数：ctx 为请求，actor 为主体，id 为合同，filename/document 为新原件，expectedVersion 为当前修订，reason 为更换原因。
// 返回值：保存的文件版本或权限、修订、原件、业务校验错误。
func (s *Service) ReplaceStampedDocument(ctx context.Context, actor Principal, id, filename string, document []byte, expectedVersion uint64, reason string) (contract.StampedDocument, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return contract.StampedDocument{}, validationFeedback("reason", "required", "正式文件更换必须填写原因，请补充后提交。")
	}
	if len([]rune(reason)) > 500 {
		return contract.StampedDocument{}, validationFeedback("reason", "max", "正式文件更换原因不能超过 500 个字符，请缩短后提交。")
	}
	if expectedVersion == 0 {
		return contract.StampedDocument{}, validationFeedback("expected_version", "required", "正式文件更换缺少当前修订号，请重新载入详情后提交。")
	}
	return s.saveStampedDocument(ctx, actor, id, filename, document, expectedVersion, reason)
}

func (s *Service) saveStampedDocument(ctx context.Context, actor Principal, id, filename string, document []byte, expectedVersion uint64, replacementReason string) (contract.StampedDocument, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return contract.StampedDocument{}, err
	}
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.stamped_pdf.upload"); err != nil {
		return contract.StampedDocument{}, err
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return contract.StampedDocument{}, err
	}
	saved, err := s.Repo.SaveStampedDocument(ctx, actor.TenantID, contract.StampedDocumentUpload{
		ContractID: id, OriginalFilename: filename, Document: document,
		UploadedAt: time.Now().UTC(), UploadedBy: actor.UserID,
		ExpectedVersion: expectedVersion, ReplacementReason: replacementReason,
	})
	if err != nil {
		return contract.StampedDocument{}, err
	}
	if s.StampedFileGateway == nil || strings.EqualFold(strings.TrimSpace(s.StampedFileMode), "legacy") {
		return saved, nil
	}
	stateRepo, hasStateRepo := s.Repo.(StampedDocumentGatewayStateRepository)
	if hasStateRepo {
		if err := stateRepo.MarkStampedDocumentGatewayPending(ctx, actor.TenantID, id, saved.Version, saved.ContentSHA256); err != nil {
			return saved, fmt.Errorf("mark file gateway upload pending: %w", err)
		}
	}
	documentHash := sha256.Sum256(document)
	// 请求 ID 绑定版本与内容哈希：同一版本重试可复用，旧版本请求不会覆盖新版本。
	requestID := fmt.Sprintf("contract-stamped-%s-v%d-%x", id, saved.Version, documentHash[:8])
	fileID, uploadErr := s.StampedFileGateway.Upload(ctx, requestID, s.StampedFileApplicationID, "CONTRACT_STAMPED_PDF", filename, "application/pdf", bytes.NewReader(document))
	if uploadErr == nil {
		uploadErr = s.StampedFileGateway.Bind(ctx, s.StampedFileApplicationID, fileID, "contract", id, "STAMPED_PDF", filename)
	}
	if uploadErr != nil {
		if hasStateRepo {
			_ = stateRepo.MarkStampedDocumentGatewayResult(ctx, actor.TenantID, id, saved.Version, saved.ContentSHA256, "FAILED", uploadErr.Error())
		}
		if strings.EqualFold(strings.TrimSpace(s.StampedFileMode), "dual") {
			// 双写灰度期间 BLOB 已按版本持久化，网关失败只留下可重试状态，不阻断合同业务。
			return saved, nil
		}
		return saved, fmt.Errorf("file gateway upload pending; legacy document retained: %w", uploadErr)
	}
	if hasStateRepo {
		if err := stateRepo.MarkStampedDocumentGatewayResult(ctx, actor.TenantID, id, saved.Version, saved.ContentSHA256, "READY", fileID); err != nil {
			return saved, fmt.Errorf("mark file gateway upload ready: %w", err)
		}
	}
	saved.PlatformFileID, saved.FileGatewayState = fileID, "READY"
	return saved, nil
}

func (s *Service) GetStampedDocument(ctx context.Context, actor Principal, id string) (contract.StampedDocument, error) {
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.document.download"); err != nil {
		return contract.StampedDocument{}, err
	}
	document, err := s.Repo.GetStampedDocument(ctx, actor.TenantID, id)
	if err != nil {
		return contract.StampedDocument{}, err
	}
	mode := strings.ToLower(strings.TrimSpace(s.StampedFileMode))
	if s.StampedFileGateway == nil || mode == "legacy" || document.PlatformFileID == "" || !strings.EqualFold(document.FileGatewayState, "READY") {
		return document, nil
	}
	content, gatewayErr := s.StampedFileGateway.Download(ctx, document.PlatformFileID)
	if gatewayErr == nil {
		// 下载内容必须与台账 SHA 一致；否则说明网关指向了另一份文件，不能静默返回。
		if digest := sha256.Sum256(content); !strings.EqualFold(hex.EncodeToString(digest[:]), document.ContentSHA256) {
			gatewayErr = fmt.Errorf("file gateway content SHA-256 does not match stamped document version %d", document.Version)
		} else {
			document.Document = content
			return document, nil
		}
	}
	if mode == "required" {
		return contract.StampedDocument{}, fmt.Errorf("download stamped document from file gateway: %w", gatewayErr)
	}
	// 双写回退只返回数据库 BLOB；其内容也按同一哈希校验，避免把不一致内容当成正式文件。
	if digest := sha256.Sum256(document.Document); document.ContentSHA256 != "" && !strings.EqualFold(hex.EncodeToString(digest[:]), document.ContentSHA256) {
		return contract.StampedDocument{}, fmt.Errorf("stamped document BLOB SHA-256 mismatch for version %d", document.Version)
	}
	return document, nil
}

func (s *Service) ListSigningRecords(ctx context.Context, actor Principal, query contract.SigningRecordQuery) (contract.SigningRecordPage, error) {
	filter, ok := actor.Scope("contract.approved.read")
	if !ok {
		return contract.SigningRecordPage{}, ErrForbidden
	}
	if query.Limit <= 0 || query.Limit > 200 {
		query.Limit = 50
	}
	if query.Offset < 0 {
		query.Offset = 0
	}
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		return scoped.ListSigningRecordsScoped(ctx, filter, query)
	}
	// 内存替身/旧仓储的兼容路径：先取上限集合，再按同一条件筛选分页。
	items, err := s.Repo.ListSigningRecords(ctx, actor.TenantID, 200)
	if err != nil {
		return contract.SigningRecordPage{}, err
	}
	filtered := make([]contract.SigningRecord, 0, len(items))
	for _, item := range items {
		if canAccessContract(filter, item.Contract) && signingRecordMatches(item, query) {
			filtered = append(filtered, item)
		}
	}
	stats := signingStatsOf(filtered)
	total := int64(len(filtered))
	offset := query.Offset
	if offset > len(filtered) {
		offset = len(filtered)
	}
	end := offset + query.Limit
	if end > len(filtered) {
		end = len(filtered)
	}
	return contract.SigningRecordPage{
		Items: filtered[offset:end], Total: total, Offset: query.Offset, Limit: query.Limit,
		HasMore: int64(end) < total, Stats: stats,
	}, nil
}

// signingRecordMatches 是签署台账在“仓储不支持 SQL 筛选”时的内存兜底。
// 约定：关键字按**字面量子串**匹配（strings.Contains），与 literalLikePattern 转义后的
// SQL LIKE 语义严格同口径——修复 LIKE 通配符之前，SQL 是通配符语义而这里是字面量语义，
// 两条路径会给出不同结果。改动任一侧时必须同时改另一侧。
func signingRecordMatches(item contract.SigningRecord, query contract.SigningRecordQuery) bool {
	keyword := strings.ToLower(strings.TrimSpace(query.Keyword))
	if keyword != "" {
		haystack := strings.ToLower(strings.Join([]string{item.Contract.Number, item.Contract.Title, item.Contract.CustomerName, item.CourierNumber}, " "))
		if !strings.Contains(haystack, keyword) {
			return false
		}
	}
	if method := strings.TrimSpace(query.Method); method != "" && item.Method != method {
		return false
	}
	switch strings.TrimSpace(query.Status) {
	case "":
		return true
	case "completed", "pending_shipment", "in_return", "pending_review":
		return string(item.Status) == strings.TrimSpace(query.Status)
	case "expired":
		// 与 SQL 台账同口径：按北京日历日比较，到期当天仍有效，次日才算“已失效”。
		return item.Status != contract.SigningCompleted && item.Contract.EndDate != nil &&
			businessclock.CalendarDayBefore(*item.Contract.EndDate, businessclock.Now())
	default:
		return false
	}
}

// signingStatsOf 是内存替身/旧仓储兼容路径的台账统计。
//
// 月界按北京业务月（ConfirmedAt 是绝对时刻，取北京本月 1 日 00:00 对应的真实瞬间），
// 到期判定按北京日历日与 SQL 路径保持一致：到期当天仍有效，次日才算过期。
func signingStatsOf(items []contract.SigningRecord) contract.SigningStats {
	now := businessclock.Now()
	monthStart := businessclock.MonthStart()
	nextMonth := monthStart.AddDate(0, 1, 0)
	stats := contract.SigningStats{Total: int64(len(items))}
	for _, item := range items {
		expired := item.Status != contract.SigningCompleted && item.Contract.EndDate != nil &&
			businessclock.CalendarDayBefore(*item.Contract.EndDate, now)
		if item.Status == contract.SigningCompleted {
			stats.Completed++
			if item.ConfirmedAt != nil && !item.ConfirmedAt.Before(monthStart) && item.ConfirmedAt.Before(nextMonth) {
				stats.Monthly++
			}
		} else if !expired {
			stats.Processing++
		}
		if expired {
			stats.Expired++
		}
	}
	return stats
}

func (s *Service) GetSigningRecord(ctx context.Context, actor Principal, id string) (contract.SigningRecord, error) {
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.approved.read"); err != nil {
		return contract.SigningRecord{}, err
	}
	filter, _ := actor.Scope("contract.approved.read")
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		return scoped.GetSigningRecordScoped(ctx, filter, id)
	}
	item, err := s.Repo.GetSigningRecord(ctx, actor.TenantID, id)
	if err == nil && !canAccessContract(filter, item.Contract) {
		return contract.SigningRecord{}, ErrForbidden
	}
	return item, err
}

// SaveSigningShipment 用途：按现有签署状态和字段长度保存快递寄送信息。
// 参数：ctx 为请求，actor 为可信主体，id 为合同标识，shipment 为待保存的快递表单。
// 返回值：成功为空；返回权限、状态、字段校验或存储错误。
func (s *Service) SaveSigningShipment(ctx context.Context, actor Principal, id string, shipment contract.SigningShipment) error {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.signing.manage"); err != nil {
		return err
	}
	// 收件人手机号长度上限（SEC-D7）：列加密密文 = 前缀 + nonce + GCM tag + Base64，
	// 只有 ≤MaxSigningPhonePlaintextLen 个字符的明文才能稳定存入 000016 迁移的
	// VARCHAR(80)；超长按参数不合法拒绝（422），而不是让 SQL 报"数据过长"。
	if phone := strings.TrimSpace(shipment.RecipientPhone); phone == "" || len([]rune(phone)) > contract.MaxSigningPhonePlaintextLen {
		return validationFeedback("recipient_phone", "length", fmt.Sprintf("收件人手机号必须为 1~%d 个字符，请重新填写。", contract.MaxSigningPhonePlaintextLen))
	}
	if len([]rune(strings.TrimSpace(shipment.CourierNumber))) > 120 ||
		len([]rune(strings.TrimSpace(shipment.RecipientName))) > 120 ||
		len([]rune(strings.TrimSpace(shipment.RecipientAddress))) > 500 {
		return signingShipmentFeedback(shipment)
	}
	// 以下为尽早失败的快速预检，非权威：判定与写入之间仍可能有并发上传/确认。
	// 权威判定在仓储层的合同行锁内条件更新（status IN pending_shipment/in_return），
	// 命中 pending_review/completed 时由仓储返回 ErrStateConflict。
	current, err := s.Repo.GetSigningRecord(ctx, actor.TenantID, id)
	if err != nil {
		return err
	}
	if current.Status == contract.SigningPendingReview || current.Status == contract.SigningCompleted {
		return apperrors.ErrStateConflict
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	return s.Repo.SaveSigningShipment(ctx, actor.TenantID, id, actor.UserID, shipment)
}

func (s *Service) MarkSigningReceived(ctx context.Context, actor Principal, id string) error {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.signing.manage"); err != nil {
		return err
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	return s.Repo.MarkSigningReceived(ctx, actor.TenantID, id, actor.UserID)
}

func (s *Service) RecordSigningReminder(ctx context.Context, actor Principal, id string) error {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.signing.manage"); err != nil {
		return err
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	return s.Repo.RecordSigningReminder(ctx, actor.TenantID, id, actor.UserID)
}

func (s *Service) ConfirmSigning(ctx context.Context, actor Principal, id string, confirmation contract.SigningConfirmation) error {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	if _, err := s.GetApprovedContract(ctx, actor, id, "contract.signing.manage"); err != nil {
		return err
	}
	if !confirmation.SealVerified || !confirmation.SignatureVerified || confirmation.SignedAt.IsZero() ||
		confirmation.DocumentVersion == 0 || strings.TrimSpace(confirmation.ContentSHA256) == "" {
		return ErrValidation
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	return s.Repo.ConfirmSigning(ctx, actor.TenantID, id, actor.UserID, confirmation)
}

type UserReference struct {
	UserID      string   `json:"user_id"`
	DisplayName string   `json:"display_name"`
	Roles       []string `json:"roles"`
}

type StartResult struct {
	ApprovalID string `json:"approval_id"`
	WorkflowID string `json:"workflow_id"`
	RunID      string `json:"run_id"`
}

type ApprovalDetail struct {
	Meta     approval.Meta           `json:"meta"`
	State    workflows.ApprovalState `json:"state"`
	Contract contract.Contract       `json:"contract"`
	Actions  []approval.Action       `json:"actions"`
	// SnapshotAvailable=false 表示部署前旧审批没有提交快照，Contract 是当前合同
	// 的降级展示；页面必须明确提示，不能把它当成历史提交内容。
	SnapshotAvailable bool `json:"snapshot_available"`
	// StateUnavailable=true 表示工作流历史已无法查询
	// （Temporal 状态过期或不可用），但不可变提交快照
	// 仍然可用，必须保持可查看。
	StateUnavailable bool `json:"state_unavailable"`
}

func (s *Service) CreateContract(ctx context.Context, actor Principal, c contract.Contract) (contract.Contract, error) {
	return s.createContract(ctx, actor, c, false)
}

// CreateExternalContract 从已校验外部原件创建普通合同草稿。
// 参数：ctx为请求上下文，actor为可信操作者，c含原件和结构化元数据。
// 返回值：冻结原件与类型的草稿；文件、权限或业务校验失败返回错误。
func (s *Service) CreateExternalContract(ctx context.Context, actor Principal, c contract.Contract) (contract.Contract, error) {
	if _, ok := actor.Scope("contract.create"); !ok {
		return c, ErrForbidden
	}
	if c.TemplateID != "" || len(c.TemplateValues) != 0 || len(c.Document) == 0 {
		return c, ErrValidation
	}
	if err := s.prepareExternalSource(&c); err != nil {
		return c, err
	}
	return s.createContract(ctx, actor, c, true)
}

// createContract 校验并冻结定价后持久化普通合同草稿。
// 参数：ctx为请求，actor为可信主体，c为合同输入，external表示外部原件。
// 返回值：完整新草稿；许可、权限、来源或定价不符返回错误。
func (s *Service) createContract(ctx context.Context, actor Principal, c contract.Contract, external bool) (contract.Contract, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return contract.Contract{}, err
	}
	c.PricingOrganizationVerified = false
	c, err := s.resolveNewPricingOrganization(ctx, actor, c)
	if err != nil {
		return c, err
	}
	c, err = s.prepareContract(ctx, actor, c, external, "contract.create")
	if err != nil {
		return c, err
	}
	c, err = s.preparePricing(ctx, actor, c, nil)
	if err != nil {
		return c, err
	}
	// 交接冻结：新建合同的责任人尚未在 prepareContract 中赋值，真正的负责人是当前
	// 操作者（persistNewContract 会写入 actor.UserID）。检查真实责任主体，空值不能放行。
	if err := s.EnsureOwnerNotFrozen(ctx, actor.TenantID, actor.UserID); err != nil {
		return c, err
	}
	filter, _ := actor.Scope("contract.create")
	return s.persistNewContract(ctx, actor, c, external, filter)
}

// prepareContract 用途：校验草稿权限、正文、权威来源、服务范围和精确付款计划。
// 参数：ctx为请求，actor为可信主体，c为草稿，external区分外部文件，permission限定业务动作。
// 返回值：规范化且通过校验的合同；任何来源、权限或财务规则不符均返回错误。
func (s *Service) prepareContract(ctx context.Context, actor Principal, c contract.Contract, external bool, permission string) (contract.Contract, error) {
	c, err := s.authorizeContractWrite(actor, c, permission)
	if err != nil {
		return c, err
	}
	if !external && c.TemplateID != "" {
		rendered, normalizedValues, err := s.renderTemplateForPermission(ctx, actor, permission, c.TemplateID, c.TemplateValues, c.AmountMinor)
		if err != nil {
			return c, err
		}
		c.TemplateValues = normalizedValues
		c.Document = rendered
		c.Content, err = docx.PlainText(rendered)
		if err != nil {
			return c, validationFeedback("file", "invalid", "合同模板原件无法读取，请重新选择有效模板或联系模板管理员。")
		}
		item, err := s.Templates.GetTemplate(ctx, actor.TenantID, c.TemplateID)
		if err != nil {
			return c, err
		}
		c.NumberFormat = item.NumberFormat
	}
	c, err = normalizeContractShape(c, external)
	if err != nil {
		return c, err
	}
	// 来源必须由明确目录解析；旧CRM/项目分支仍执行原可见性及归属校验。
	resolved, err := s.prepareContractReferences(ctx, actor, c, external, permission)
	if err != nil {
		return c, err
	}
	return finalizeContractCommercials(resolved)
}

// authorizeContractWrite 校验草稿写入的数据范围，并把自助范围固定为当前身份。
// 参数：actor 为可信主体，c 为待写合同，permission 为业务动作权限。
// 返回值：可能补写 OwnerIdentityID 的合同副本；越权返回 ErrForbidden。
func (s *Service) authorizeContractWrite(actor Principal, c contract.Contract, permission string) (contract.Contract, error) {
	filter, ok := actor.Scope(permission)
	if !ok {
		return c, ErrForbidden
	}
	if filter.AllowSelf {
		c.OwnerIdentityID = actor.IdentityID
	}
	if !filter.AllowAll && !filter.AllowSelf && !containsString(filter.OrganizationIDs, c.OwnerOrgID) && !containsString(filter.ProjectIDs, c.ProjectID) {
		return c, ErrForbidden
	}
	selfOwnedOrganization := filter.AllowSelf && c.PricingOrganizationVerified &&
		c.OwnerIdentityID == actor.IdentityID
	organizationGranted := filter.AllowAll || selfOwnedOrganization ||
		containsString(filter.OrganizationIDs, c.OwnerOrgID)
	if c.OwnerOrgID != "" && !organizationGranted {
		return c, ErrForbidden
	}
	if c.ProjectID != "" && !filter.AllowAll && !containsString(filter.ProjectIDs, c.ProjectID) {
		return c, ErrForbidden
	}
	return c, nil
}

// normalizeContractShape 用途：规范化合同文本字段并校验形状（不含来源引用解析）。
// 参数：c 为待校验合同，external 区分外部原件入口。
// 返回值：规范化后的合同；字段缺失、枚举不符或超长返回 ErrValidation。
func normalizeContractShape(c contract.Contract, external bool) (contract.Contract, error) {
	c.Title = strings.TrimSpace(c.Title)
	c.Type = strings.TrimSpace(c.Type)
	c.OpportunityID = strings.TrimSpace(c.OpportunityID)
	c.OpportunityName = strings.TrimSpace(c.OpportunityName)
	c.CustomerName = strings.TrimSpace(c.CustomerName)
	c.CustomerAddress = strings.TrimSpace(c.CustomerAddress)
	c.CustomerContact = strings.TrimSpace(c.CustomerContact)
	c.CustomerPhone = strings.TrimSpace(c.CustomerPhone)
	if external {
		c.ServiceItems = normalizeExternalServiceItems(c.ServiceItems)
	}
	if err := validateContractTextLengths(c); err != nil {
		return c, err
	}
	commonInvalid := c.Title == "" || c.Type == "" || c.AmountMinor < 0 || c.Content == "" && len(c.Document) == 0
	if external {
		if commonInvalid || c.TemplateID != "" || c.Type != "直签" && c.Type != "三方" ||
			c.AmountMinor <= 0 || !validExternalServiceItems(c.ServiceItems) {
			return c, contractShapeFeedback(c, external)
		}
		return c, nil
	}
	if commonInvalid || c.TemplateID == "" || !validServiceItems(c.ServiceItems) ||
		c.OpportunityID != "" && c.CRMCustomerID == 0 {
		return c, contractShapeFeedback(c, external)
	}
	return c, nil
}

// finalizeContractCommercials 用途：由服务项派生合同字段并规范化日期、币种与付款计划。
// 参数：c 为已通过来源解析的合同。
// 返回值：完整可持久化的合同；服务项为空、日期倒挂或付款计划不合法返回 ErrValidation。
func finalizeContractCommercials(c contract.Contract) (contract.Contract, error) {
	if len(c.ServiceItems) == 0 {
		return c, validationFeedback("service_items", "required", "请至少添加一个服务项后保存。")
	}
	c.ServiceType = c.ServiceItems[0].ServiceType
	c.Systems = flattenedSystems(c.ServiceItems)
	if c.StartDate != nil && c.EndDate != nil && c.StartDate.After(*c.EndDate) {
		return c, validationFeedback("end_date", "date", "结束日期不能早于开始日期，请调整后保存。")
	}
	if c.Currency == "" {
		c.Currency = "CNY"
	}
	c.Currency = strings.ToUpper(strings.TrimSpace(c.Currency))
	if len(c.Currency) != 3 {
		return c, validationFeedback("currency", "format", "币种必须为三位字母代码，请重新填写。")
	}
	for _, char := range c.Currency {
		if char < 'A' || char > 'Z' {
			return c, validationFeedback("currency", "format", "币种必须为三位字母代码，请重新填写。")
		}
	}
	terms, err := contract.NormalizePaymentTerms(c.PaymentTerms, c.AmountMinor, c.Currency)
	if err != nil {
		return c, paymentTermsFeedback(err)
	}
	c.PaymentTerms = terms
	if c.NumberFormat == "" {
		c.NumberFormat = contracttemplate.DefaultNumberFormat
	}
	return c, nil
}

// validateContractTextLengths 用途：按现有列宽校验合同文本并提供具体字段位置。
// 参数：c 为待持久化合同，所有字符长度继续按 rune 计算。
// 返回值：无错误或带安全字段、服务项序号的校验错误。
func validateContractTextLengths(c contract.Contract) error {
	checks := []struct {
		value string
		label string
		field string
		max   int
	}{
		{c.Title, "合同名称", "title", 255}, {c.Type, "合同类型", "contract_type", 64},
		{c.OpportunityID, "关联商机", "opportunity_id", 64}, {c.OpportunityName, "商机名称", "opportunity_name", 255},
		{c.CustomerName, "客户名称", "customer_name", 255}, {c.CustomerAddress, "客户地址", "customer_address", 500},
		{c.CustomerContact, "客户联系人", "customer_contact", 128}, {c.CustomerPhone, "客户联系电话", "customer_phone", 64},
		{c.CustomerCreditLevel, "客户信用等级", "customer_credit_level", 16}, {c.NumberFormat, "合同编号格式", "number_format", 160},
		{c.TemplateID, "合同模板", "template_id", 26}, {c.ProjectID, "关联项目", "project_id", 64}, {c.OwnerOrgID, "所属组织", "owner_org_id", 64},
	}
	for _, check := range checks {
		if len([]rune(strings.TrimSpace(check.value))) > check.max {
			return validationFeedback(check.field, "max", fmt.Sprintf("%s不能超过 %d 个字符，请缩短后保存。", check.label, check.max))
		}
	}
	for index, item := range c.ServiceItems {
		itemChecks := []struct {
			value string
			label string
			field string
			max   int
		}{
			{item.ServiceType, "服务类型", "service_type", 64}, {item.Name, "服务名称", "name", 255},
			{item.Site, "实施场所", "site", 255}, {item.Batch, "实施批次", "batch", 120},
			{item.Category, "检测类别", "category", 120}, {item.Requirement, "服务需求", "requirement", 1000},
		}
		for _, check := range itemChecks {
			if len([]rune(strings.TrimSpace(check.value))) > check.max {
				return validationFeedback(fmt.Sprintf("service_items[%d].%s", index, check.field), "max",
					fmt.Sprintf("服务项 %d 的%s不能超过 %d 个字符，请缩短后保存。", index+1, check.label, check.max))
			}
		}
		for systemIndex, system := range item.Systems {
			if len([]rune(strings.TrimSpace(system.Name))) > 255 {
				return validationFeedback(fmt.Sprintf("service_items[%d].systems[%d].name", index, systemIndex), "max",
					fmt.Sprintf("服务项 %d 的系统名称不能超过 255 个字符，请缩短后保存。", index+1))
			}
		}
	}
	for _, value := range c.TemplateValues {
		if len([]rune(value)) > 2000 {
			return validationFeedback("template_values", "max", "模板字段内容不能超过 2000 个字符，请缩短后保存。")
		}
	}
	return nil
}

// persistNewContract 以真实创建人和原件信息持久化合同并同步网关副本。
// 参数：ctx为请求上下文，actor为操作者，c为已校验合同，external标识外部原件，filter为创建范围。
// 返回值：新草稿；许可或持久化失败返回错误，副本失败按既有模式记录。
func (s *Service) persistNewContract(ctx context.Context, actor Principal, c contract.Contract, external bool, filter contract.ScopeFilter) (contract.Contract, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return contract.Contract{}, err
	}
	c.ID, c.TenantID, c.OwnerUserID, c.OwnerDisplayName, c.Status = ulid.Make().String(), actor.TenantID, actor.UserID, actor.DisplayName, contract.StatusDraft
	c.CreatedBy = actor.UserID
	c.Number = "" // 草稿绝不接受调用方提供的正式合同编号。
	if c.OwnerIdentityID == "" && filter.AllowAll {
		c.OwnerIdentityID = actor.IdentityID
	}
	hashSource := []byte(c.Content)
	if len(c.Document) > 0 {
		hashSource = c.Document
	}
	hash := sha256.Sum256(hashSource)
	c.ContentHash = hex.EncodeToString(hash[:])
	if external && s.StampedFileGateway != nil && !strings.EqualFold(strings.TrimSpace(s.StampedFileMode), "legacy") {
		purpose, filename, mediaType := sourceGatewayMetadata(c)
		fileID, uploadErr := s.StampedFileGateway.Upload(ctx, "contract-external-"+c.ID, s.StampedFileApplicationID, purpose, filename, mediaType, bytes.NewReader(c.Document))
		if uploadErr != nil {
			if strings.EqualFold(strings.TrimSpace(s.StampedFileMode), "required") {
				return c, fmt.Errorf("contract source file gateway: %w", uploadErr)
			}
			c.SourceFileStatus = "FAILED"
		} else {
			c.SourceFileID, c.SourceFileStatus = fileID, "PENDING"
		}
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return contract.Contract{}, err
	}
	if err := s.Repo.CreateContract(ctx, c, actor.UserID); err != nil {
		return c, err
	}
	if external && c.SourceFileID != "" {
		_, filename, _ := sourceGatewayMetadata(c)
		bindErr := s.StampedFileGateway.Bind(ctx, s.StampedFileApplicationID, c.SourceFileID, "contract", c.ID, "EXTERNAL_SOURCE", filename)
		state, detail := "READY", ""
		if bindErr != nil {
			state, detail = "FAILED", bindErr.Error()
		}
		c.SourceFileStatus = state
		if repository, ok := s.Repo.(SourceFileGatewayStateRepository); ok {
			_ = repository.MarkContractSourceGatewayResult(ctx, c.TenantID, c.ID, c.SourceFileID, state, detail)
		}
	}
	c.Version = 1
	return c, nil
}

func validOptionalCRMID(value string) bool {
	if value == "" {
		return true
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	return err == nil && parsed > 0
}

func normalizeExternalServiceItems(items []contract.ServiceItem) []contract.ServiceItem {
	normalized := append([]contract.ServiceItem(nil), items...)
	for index := range normalized {
		item := &normalized[index]
		item.SourceID = ""
		item.ServiceType = strings.TrimSpace(item.ServiceType)
		item.Name = strings.TrimSpace(item.Name)
		if item.Name == "" {
			item.Name = item.ServiceType
		}
		item.Site = strings.TrimSpace(item.Site)
		item.Batch = strings.TrimSpace(item.Batch)
		item.Category = strings.TrimSpace(item.Category)
		item.Requirement = strings.TrimSpace(item.Requirement)
		item.TestMode = strings.ToUpper(strings.TrimSpace(item.TestMode))
		item.Systems = append([]contract.SystemInfo(nil), item.Systems...)
		for systemIndex := range item.Systems {
			item.Systems[systemIndex].Name = strings.TrimSpace(item.Systems[systemIndex].Name)
			item.Systems[systemIndex].Level = strings.TrimSpace(item.Systems[systemIndex].Level)
		}
	}
	return normalized
}

func validExternalServiceItems(items []contract.ServiceItem) bool {
	if len(items) == 0 || len(items) > 20 {
		return false
	}
	for _, item := range items {
		if item.ServiceType == "" || item.Site == "" || item.Batch == "" || item.Category == "" ||
			(item.TestMode != "STANDARD" && item.TestMode != "PENETRATION") || !validSystems(item.Systems) {
			return false
		}
	}
	return true
}

func validSystems(items []contract.SystemInfo) bool {
	if len(items) > 15 {
		return false
	}
	levels := map[string]bool{"一级": true, "二级": true, "三级": true, "四级": true}
	for _, item := range items {
		if item.Name == "" || !levels[item.Level] {
			return false
		}
	}
	return true
}

func validServiceItems(items []contract.ServiceItem) bool {
	if len(items) == 0 || len(items) > 20 {
		return false
	}
	for _, item := range items {
		mode := strings.ToUpper(strings.TrimSpace(item.TestMode))
		if item.ServiceType == "" || !validSystems(item.Systems) || (mode != "" && mode != "STANDARD" && mode != "PENETRATION") {
			return false
		}
	}
	return true
}

func flattenedSystems(items []contract.ServiceItem) []contract.SystemInfo {
	result := make([]contract.SystemInfo, 0)
	for _, item := range items {
		result = append(result, item.Systems...)
	}
	return result
}

func (s *Service) SubmitContract(ctx context.Context, actor Principal, contractID string, termsIdentical bool) (StartResult, error) {
	return s.SubmitContractVersion(ctx, actor, contractID, termsIdentical, 0)
}

// SubmitContractVersion 以当前版本提交普通合同审批并保持来源策略约束。
// 参数：ctx/actor为上下文与主体，contractID为合同，termsIdentical为条款声明，expectedVersion为并发版本。
// 返回值：已启动审批标识或校验、权限、状态冲突及工作流错误。
func (s *Service) SubmitContractVersion(ctx context.Context, actor Principal, contractID string, termsIdentical bool, expectedVersion uint64) (StartResult, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return StartResult{}, err
	}
	filter, ok := actor.Scope("contract.create")
	if !ok {
		return StartResult{}, ErrForbidden
	}
	c, err := s.getContractScoped(ctx, filter, contractID)
	if err != nil {
		return StartResult{}, err
	}
	if !contract.OperationalOrigin(c) {
		return StartResult{}, ErrImportUnsupported
	}
	if c.Status != contract.StatusDraft {
		return StartResult{}, apperrors.ErrStateConflict
	}
	if expectedVersion != 0 && c.Version != expectedVersion {
		return StartResult{}, apperrors.ErrVersionConflict
	}
	if !draftActorAllowed(actor, c) {
		return StartResult{}, ErrForbidden
	}
	rules, err := s.Repo.ListEnabledRules(ctx, actor.TenantID)
	if err != nil {
		return StartResult{}, err
	}
	matched, err := approval.MatchHighest(rules, approval.Facts{AmountMinor: c.AmountMinor, ServiceType: c.ServiceType, CustomerCreditLevel: c.CustomerCreditLevel, ContractType: c.Type, TermsIdentical: termsIdentical})
	if err != nil {
		return StartResult{}, err
	}
	nodes := defaultNodes()
	var ruleID string
	var ruleVersion uint64
	if matched != nil {
		nodes, ruleID, ruleVersion = matched.Nodes, matched.ID, matched.Version
	}
	if err := s.resolveNodes(ctx, actor, nodes); err != nil {
		return StartResult{}, err
	}
	approvalID := ulid.Make().String()
	workflowID := fmt.Sprintf("contract-approval:%s:%s:v%d", actor.TenantID, contractID, c.Version)
	in := workflows.ContractApprovalInput{ApprovalID: approvalID, TenantID: actor.TenantID, ContractID: contractID, ContractVersion: c.Version, ApplicantUserID: actor.UserID, ApplicantDisplayName: actor.DisplayName, ContentHash: c.ContentHash, RuleID: ruleID, RuleVersion: ruleVersion, Nodes: nodes, DefaultNodeTimeout: s.NodeTimeout, ReminderInterval: s.ReminderInterval, Audit: auditMetaFromContext(ctx)}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return StartResult{}, err
	}
	run, err := s.Temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: workflowID, TaskQueue: s.taskQueue(), WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE}, workflows.ContractApprovalWorkflowName, in)
	if err != nil {
		var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &alreadyStarted) {
			return StartResult{}, apperrors.ErrStateConflict
		}
		return StartResult{}, err
	}
	return StartResult{ApprovalID: approvalID, WorkflowID: run.GetID(), RunID: run.GetRunID()}, nil
}

// MaxStatusChangeReasonRunes 是合同状态变更原因的最大长度（与 lifecycle.reason 列 VARCHAR(1000) 对齐）。
// 在应用层拦一次，既有 HTTP 直接变更、也有审批工作流入参，避免超长原因到库层才失败或被截断。
const MaxStatusChangeReasonRunes = 1000

// ChangeStatus 用途：通过现审批路径变更普通合同状态，拒绝历史基线改写。
// 参数：ctx/actor为上下文与主体，contractID/version为目标及版本，target为状态，reason为业务原因。
// 返回值：审批启动结果或权限、状态、版本与依赖错误。
func (s *Service) ChangeStatus(ctx context.Context, actor Principal, contractID string, version uint64, target contract.Status, reason string) (StartResult, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return StartResult{}, err
	}
	filter, ok := s.contractScope(actor, "contract.edit")
	if !ok {
		return StartResult{}, ErrForbidden
	}
	if reason == "" {
		return StartResult{}, ErrValidation
	}
	if utf8.RuneCountInString(reason) > MaxStatusChangeReasonRunes {
		return StartResult{}, validationFeedback("reason", "max", fmt.Sprintf("变更原因不能超过%d个字符，请缩短后提交。", MaxStatusChangeReasonRunes))
	}
	c, err := s.getContractScoped(ctx, filter, contractID)
	if err != nil {
		return StartResult{}, err
	}
	if !contract.OperationalOrigin(c) {
		return StartResult{}, ErrImportUnsupported
	}
	if c.Version != version {
		return StartResult{}, apperrors.ErrVersionConflict
	}
	if err := contract.ValidateTransition(c.Status, target); err != nil {
		return StartResult{}, err
	}
	if !target.RequiresApproval() {
		key := ulid.Make().String()
		if err := s.checkBusinessLicense(ctx); err != nil {
			return StartResult{}, err
		}
		return StartResult{}, s.Repo.TransitionDirect(ctx, actor.TenantID, contractID, version, target, actor.UserID, reason, key)
	}
	directory, directoryErr := s.loadPersonnel(ctx, actor, []string{"admin"})
	if directoryErr != nil {
		return StartResult{}, directoryErr
	}
	admins := approversForRole(directory, "admin")
	if len(admins) == 0 {
		return StartResult{}, &ApprovalAssigneeUnavailableError{RoleCodes: []string{"admin"}}
	}
	approvalID := ulid.Make().String()
	workflowID := fmt.Sprintf("status-change:%s:%s:v%d:%s", actor.TenantID, contractID, version, approvalID)
	in := workflows.StatusChangeInput{RequireExisting: true, ApprovalID: approvalID, TenantID: actor.TenantID, ContractID: contractID, ContractVersion: version, ApplicantUserID: actor.UserID, ApplicantDisplayName: actor.DisplayName, FromStatus: c.Status, TargetStatus: target, Reason: reason, AdminUserIDs: admins, Timeout: s.NodeTimeout, Audit: auditMetaFromContext(ctx)}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return StartResult{}, err
	}
	store, ok := s.Repo.(StatusChangeApprovalAcceptor)
	if !ok {
		return StartResult{}, fmt.Errorf("status change acceptance store is not configured")
	}
	if s.Temporal == nil {
		return StartResult{}, ErrApprovalWorkflowUnavailable
	}
	timeout := s.NodeTimeout
	if timeout <= 0 {
		timeout = 72 * time.Hour
	}
	start := workflows.StartApprovalActivityInput{
		ApprovalID: approvalID, TenantID: actor.TenantID, ContractID: contractID,
		ExpectedVersion: version, ApplicantUserID: actor.UserID,
		ApplicantDisplayName: actor.DisplayName, Kind: approval.KindStatusChange,
		FromStatus: c.Status, TargetStatus: target, Reason: reason, WorkflowID: workflowID,
		Audit: auditMetaFromContext(ctx), Nodes: []approval.Node{{
			ID: "admin", Name: "管理员审批", RoleCode: "admin", AssigneeIDs: admins,
			Countersign: approval.CountersignAny, Timeout: timeout,
		}},
	}
	var run client.WorkflowRun
	err = store.AcceptStatusChange(ctx, start, func(startCtx context.Context) (string, error) {
		// 有界启动RPC位于受理事务内，避免业务行锁被不可达的Temporal无限占用。
		startCtx, cancel := context.WithTimeout(startCtx, 5*time.Second)
		defer cancel()
		if err := s.checkBusinessLicense(startCtx); err != nil {
			return "", err
		}
		var startErr error
		run, startErr = s.Temporal.ExecuteWorkflow(startCtx, client.StartWorkflowOptions{
			ID: workflowID, TaskQueue: s.taskQueue(),
			WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		}, workflows.StatusChangeWorkflowName, in)
		if startErr != nil {
			return "", startErr
		}
		return run.GetRunID(), nil
	})
	if err != nil {
		var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &alreadyStarted) {
			return StartResult{}, apperrors.ErrStateConflict
		}
		return StartResult{}, err
	}
	return StartResult{ApprovalID: approvalID, WorkflowID: run.GetID(), RunID: run.GetRunID()}, nil
}

// Command 用途：校验原审批命令权限、节点状态与输入后向流程发送命令。
// 参数：ctx 为请求，actor 为可信主体，approvalID 为审批标识，command 为待执行审批动作。
// 返回值：受理的命令标识或权限、状态、输入校验及流程依赖错误。
func (s *Service) Command(ctx context.Context, actor Principal, approvalID string, command workflows.ApprovalCommand) (string, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return "", err
	}
	meta, state, err := s.queryApprovalState(ctx, actor, approvalID)
	if err != nil {
		return "", err
	}
	switch command.Action {
	case workflows.ActionWithdraw:
		if meta.ApplicantUserID != actor.UserID {
			return "", ErrForbidden
		}
	case workflows.ActionUrge:
		if meta.ApplicantUserID != actor.UserID && !actor.Has("approval.manage") {
			return "", ErrForbidden
		}
	case workflows.ActionComment:
		if !actor.Has("approval.view") && meta.ApplicantUserID != actor.UserID {
			return "", ErrForbidden
		}
	case workflows.ActionApprove:
		// BIZ-CONTRACT-03 分离职责：申请人不得批准自己发起的审批。工作流层
		// 已有同样的门禁，这里提前拒绝是为了不把注定被丢弃的 Signal 当成
		// 成功返回 commandID（假成功）。
		if !actor.Has("approval.process") {
			return "", ErrForbidden
		}
		if meta.ApplicantUserID == actor.UserID {
			return "", ErrForbidden
		}
	case workflows.ActionReject, workflows.ActionAddSign, workflows.ActionTransfer, workflows.ActionReturn:
		if !actor.Has("approval.process") {
			return "", ErrForbidden
		}
	default:
		return "", ErrValidation
	}
	if command.Action != workflows.ActionWithdraw && command.Action != workflows.ActionUrge && command.Action != workflows.ActionComment {
		if command.OriginNodeID == "" || command.OriginNodeRevision == nil {
			return "", validationFeedback("origin_node_id", "missing", "审批详情已不完整，请刷新审批详情后重试。")
		}
		command.ActorUserID = actor.UserID
		commandID := approvalCommandID(actor.TenantID, approvalID, command)
		if containsString(state.ProcessedCommandIDs, commandID) {
			return commandID, nil
		}
		if state.Status != approval.StatusRunning || state.CurrentNodeIndex < 0 || state.CurrentNodeIndex >= len(state.Nodes) {
			return "", apperrors.ErrStateConflict
		}
		node := state.Nodes[state.CurrentNodeIndex]
		if node.Node.ID != command.OriginNodeID || node.Revision != *command.OriginNodeRevision || node.Status != approval.NodeActive {
			return "", apperrors.ErrStateConflict
		}
		if !containsString(node.Node.AssigneeIDs, actor.UserID) {
			return "", ErrForbidden
		}
	}
	if meta.Status != approval.StatusRunning {
		return "", apperrors.ErrStateConflict
	}
	if len([]rune(command.Comment)) > 2000 {
		return "", validationFeedback("comment", "max", "审批意见不能超过 2000 个字符，请缩短后提交。")
	}
	// 命令目标用户直接进入工作流的加签/转派节点，必须在发信号前限制规模与单个标识长度，
	// 避免一次命令把审批链或通知扇出放大到不可控。
	if len(command.TargetUserIDs) > maxApprovalCommandTargets {
		return "", validationFeedback("target_user_ids", "max", fmt.Sprintf("审批目标用户不能超过 %d 个，请减少人员后提交。", maxApprovalCommandTargets))
	}
	for _, target := range command.TargetUserIDs {
		if len([]rune(target)) > maxApprovalCommandTargetLength {
			return "", validationFeedback("target_user_ids", "max", "所选审批人员信息不符合长度要求，请从人员目录重新选择。")
		}
	}
	if command.Action == workflows.ActionAddSign {
		directory, directoryErr := s.loadPersonnel(ctx, actor, []string{"admin", "sales_director", "tech_director", "finance_director"})
		if directoryErr != nil {
			return "", directoryErr
		}
		if err := validateApprovalProcessTargets(directory, command.TargetUserIDs); err != nil {
			return "", err
		}
	}
	// 审批规则节点指派总监角色的所有有效用户。新命令携带
	// 或签策略，使运行中的工作流无需在引入该行为时
	// 改写历史决策。
	command.RoleNodeOrSign = command.Action == workflows.ActionApprove
	command.ActorUserID, command.ActorDisplayName, command.OccurredAt = actor.UserID, actor.DisplayName, time.Now().UTC()
	command.CommandID = ulid.Make().String()
	if command.OriginNodeID != "" {
		command.CommandID = approvalCommandID(actor.TenantID, approvalID, command)
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return "", err
	}
	if err := s.Temporal.SignalWorkflow(ctx, meta.WorkflowID, meta.RunID, workflows.CommandSignalName, command); err != nil {
		return "", fmt.Errorf("%w: signal approval workflow %s: %v", ErrApprovalWorkflowUnavailable, meta.WorkflowID, err)
	}
	return command.CommandID, nil
}

// ReassignApprovalNode 通过工作流命令转派并查询实际执行结果。
// 参数：ctx为上下文，其余参数为租户、审批、节点、原接任人、原因及稳定交接幂等键。
// 返回值：已确认执行的工作流证据引用或可重试冲突。
func (s *Service) ReassignApprovalNode(ctx context.Context, tenantID, approvalID, nodeID, fromUserID, toUserID, reason, idempotencyKey string) (string, error) {
	tenantID, approvalID, nodeID = strings.TrimSpace(tenantID), strings.TrimSpace(approvalID), strings.TrimSpace(nodeID)
	fromUserID, toUserID = strings.TrimSpace(fromUserID), strings.TrimSpace(toUserID)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if tenantID == "" || approvalID == "" || nodeID == "" || fromUserID == "" || toUserID == "" || fromUserID == toUserID || idempotencyKey == "" {
		return "", ErrValidation
	}
	if s.Temporal == nil {
		return "", fmt.Errorf("approval workflow client is unavailable: %w", ErrHandoverConflict)
	}
	meta, err := s.Repo.GetApprovalMeta(ctx, tenantID, approvalID)
	if err != nil {
		return "", err
	}
	if meta.Status != approval.StatusRunning {
		return "", fmt.Errorf("approval %s is %s and cannot transfer: %w", approvalID, meta.Status, ErrHandoverConflict)
	}
	state, err := s.queryApprovalWorkflowState(ctx, meta.WorkflowID, meta.RunID)
	if err != nil {
		return "", err
	}
	evidence := "approval-workflow:" + meta.WorkflowID + "/" + meta.RunID + "#" + handoverCommandID(idempotencyKey)
	node := runtimeNodeByID(state, nodeID)
	if node == nil {
		return "", fmt.Errorf("approval node %s not found: %w", nodeID, ErrHandoverConflict)
	}
	if containsString(node.Node.AssigneeIDs, toUserID) && !containsString(node.Node.AssigneeIDs, fromUserID) {
		// 上一次已执行、但回执未落库：同一幂等键直接视为完成。
		if confirmed, err := s.approvalTransferPersisted(ctx, tenantID, approvalID, nodeID, fromUserID, handoverCommandID(idempotencyKey)); err != nil {
			return "", err
		} else if confirmed {
			return evidence, nil
		}
		return "", fmt.Errorf("transfer projection not confirmed: %w", ErrHandoverConflict)
	}
	if node.Status != approval.NodeActive || !containsString(node.Node.AssigneeIDs, fromUserID) {
		return "", fmt.Errorf("approval node %s is not active for %s: %w", nodeID, fromUserID, ErrHandoverConflict)
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return "", err
	}
	command := workflows.ApprovalCommand{
		CommandID: handoverCommandID(idempotencyKey), Action: workflows.ActionTransfer,
		ActorUserID: fromUserID, Comment: reason, TargetUserIDs: []string{toUserID},
		TargetNodeID: nodeID, OriginNodeID: nodeID, OriginNodeRevision: &node.Revision, OccurredAt: time.Now().UTC(),
	}
	if err := s.Temporal.SignalWorkflow(ctx, meta.WorkflowID, meta.RunID, workflows.CommandSignalName, command); err != nil {
		return "", fmt.Errorf("signal approval transfer %s: %w", meta.WorkflowID, err)
	}
	// 等待命令被工作流实际消费；超时返回可重试错误，交接服务据此写 RETRYABLE，
	// 绝不在 Signal 刚返回时就宣告 APPLIED。
	deadline := time.Now().Add(8 * time.Second)
	for {
		current, queryErr := s.queryApprovalWorkflowState(ctx, meta.WorkflowID, meta.RunID)
		if queryErr == nil {
			applied := runtimeNodeByID(current, nodeID)
			if applied != nil && containsString(applied.Node.AssigneeIDs, toUserID) && !containsString(applied.Node.AssigneeIDs, fromUserID) {
				if confirmed, err := s.approvalTransferPersisted(ctx, tenantID, approvalID, nodeID, fromUserID, command.CommandID); err != nil {
					return "", err
				} else if confirmed {
					return evidence, nil
				}
			}
			if current.Status != approval.StatusRunning {
				return "", fmt.Errorf("approval %s completed before transfer was applied: %w", approvalID, ErrHandoverConflict)
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("approval transfer signal was accepted but not applied in time: %w", ErrHandoverConflict)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func auditMetaFromContext(ctx context.Context) workflows.AuditMeta {
	meta := auditctx.FromContext(ctx)
	return workflows.AuditMeta{LoginIP: meta.LoginIP, ClientIP: meta.ClientIP, IPSource: meta.IPSource, RequestID: meta.RequestID}
}

func (s *Service) queryApprovalWorkflowState(ctx context.Context, workflowID, runID string) (workflows.ApprovalState, error) {
	encoded, err := s.Temporal.QueryWorkflow(ctx, workflowID, runID, workflows.StateQueryName)
	if err != nil {
		return workflows.ApprovalState{}, fmt.Errorf("%w: query approval workflow %s: %v", ErrApprovalWorkflowUnavailable, workflowID, err)
	}
	var state workflows.ApprovalState
	if err := encoded.Get(&state); err != nil {
		return workflows.ApprovalState{}, fmt.Errorf("%w: decode approval workflow %s state: %v", ErrApprovalWorkflowUnavailable, workflowID, err)
	}
	return state, nil
}

func runtimeNodeByID(state workflows.ApprovalState, nodeID string) *workflows.RuntimeNode {
	for index := range state.Nodes {
		if state.Nodes[index].Node.ID == nodeID {
			return &state.Nodes[index]
		}
	}
	return nil
}

// handoverCommandID 由交接幂等键派生固定 26 位命令 ID（与 con_approval_action.command_id 对齐），
// 保证 Signal 重试复用同一个工作流命令。
func handoverCommandID(idempotencyKey string) string {
	digest := sha256.Sum256([]byte("handover-command:" + idempotencyKey))
	return hex.EncodeToString(digest[:13])
}

// GetApprovalDetail 用途：读取经当前归属授权的冻结审批历史，不降级展示墓碑正文。
// 参数：ctx 和 actor 为请求与可信主体，approvalID 为本租户审批身份。
// 返回值：审批快照、状态与动作；缺少快照的已删除记录不提供当前正文。
func (s *Service) GetApprovalDetail(ctx context.Context, actor Principal, approvalID string) (ApprovalDetail, error) {
	meta, err := s.Repo.GetApprovalMeta(ctx, actor.TenantID, approvalID)
	if err != nil {
		return ApprovalDetail{}, err
	}
	current, err := s.approvalHistoryContract(ctx, actor, meta.ContractID)
	if err != nil {
		return ApprovalDetail{}, err
	}
	if !actor.Has("approval.view") && !actor.Has("approval.process") && meta.ApplicantUserID != actor.UserID {
		return ApprovalDetail{}, ErrForbidden
	}
	snapshot, found, err := s.Repo.GetApprovalSnapshot(ctx, actor.TenantID, approvalID)
	if err != nil {
		return ApprovalDetail{}, err
	}
	if !found {
		if current.DeletedAt != nil {
			return ApprovalDetail{}, apperrors.ErrNotFound
		}
		snapshot, err = s.getApprovalContract(ctx, actor, meta.ContractID)
		if err != nil {
			return ApprovalDetail{}, err
		}
	}
	state, stateErr := s.queryApprovalWorkflowState(ctx, meta.WorkflowID, meta.RunID)
	if stateErr != nil && !found {
		return ApprovalDetail{}, stateErr
	}
	actions, err := s.Repo.ListApprovalActions(ctx, actor.TenantID, approvalID)
	if err != nil {
		return ApprovalDetail{}, err
	}
	if actions == nil {
		actions = []approval.Action{}
	}
	return ApprovalDetail{Meta: meta, State: state, Contract: snapshot, Actions: actions,
		SnapshotAvailable: found, StateUnavailable: stateErr != nil}, nil
}

// RecoverApproval 用途：按持久化终决议收口已明确停止且尚未应用的审批。
// 参数：ctx为请求上下文，actor为恢复管理员，approvalID为本租户审批身份。
// 返回值：已完成或恢复成功时为空，否则返回权限、执行状态或持久化错误。
func (s *Service) RecoverApproval(ctx context.Context, actor Principal, approvalID string) error {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	if !actor.Has("approval.manage") && !hasRole(actor, "admin") {
		return ErrForbidden
	}
	meta, err := s.Repo.GetApprovalMeta(ctx, actor.TenantID, strings.TrimSpace(approvalID))
	if err != nil {
		return err
	}
	if meta.CompletionApplied {
		return nil
	}
	store, ok := s.Repo.(ApprovalRecoveryStore)
	if !ok {
		return fmt.Errorf("approval recovery store is not configured")
	}
	if s.Temporal == nil {
		return fmt.Errorf("approval workflow client is unavailable: %w", ErrApprovalWorkflowUnavailable)
	}
	desc, err := s.Temporal.DescribeWorkflow(ctx, meta.WorkflowID, meta.RunID)
	if err != nil {
		return fmt.Errorf("%w: describe approval workflow %s: %v", ErrApprovalWorkflowUnavailable, meta.WorkflowID, err)
	}
	// DescribeWorkflow 的 RawResponse 为完整服务端响应；nil 时状态为零值（UNSPECIFIED），
	// 会落入 default 分支返回 WORKFLOW_NOT_STOPPED，与原 GetWorkflowExecutionInfo().GetStatus() 的
	// nil 安全行为一致。
	var workflowStatus enums.WorkflowExecutionStatus
	if desc != nil && desc.RawResponse != nil {
		workflowStatus = desc.RawResponse.GetWorkflowExecutionInfo().GetStatus()
	}
	switch workflowStatus {
	case enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, enums.WORKFLOW_EXECUTION_STATUS_FAILED,
		enums.WORKFLOW_EXECUTION_STATUS_CANCELED, enums.WORKFLOW_EXECUTION_STATUS_TERMINATED,
		enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:
	default:
		return stateFeedback("WORKFLOW_NOT_STOPPED", "审批流程尚未明确结束，不能人工收口；请等待执行，持续未结束时联系管理员检查审批服务。")
	}
	state, found, err := store.GetApprovalRuntimeState(ctx, actor.TenantID, meta.ID)
	if err != nil {
		return err
	}
	if !found {
		return stateFeedback("RUNTIME_STATE_MISSING", "审批没有持久化运行状态，无法安全恢复；请联系管理员核对审批运行记录。")
	}
	status := state.Status
	if status == approval.StatusRunning {
		// 最后一个节点已通过时，工作流会在 CompleteApproval 之前把索引推进到末尾；
		// 只有这种明确的终态才允许自动判定通过，运行中节点必须人工复核。
		if len(state.Nodes) == 0 || state.CurrentNodeIndex != len(state.Nodes) {
			return stateFeedback("APPROVAL_NODE_UNFINISHED", "审批流程停在未完成的审批节点，不能人工收口；请联系管理员人工复核后再处理。")
		}
		for _, node := range state.Nodes {
			if node.Status != approval.NodeApproved {
				return stateFeedback("APPROVAL_NODES_NOT_APPROVED", "审批节点尚未全部通过，不能人工收口；请先核对各节点处理结果。")
			}
		}
		status = approval.StatusApproved
	}
	switch status {
	case approval.StatusApproved, approval.StatusRejected, approval.StatusWithdrawn, approval.StatusExpired:
	default:
		return stateFeedback("RUNTIME_STATE_UNSUPPORTED", "审批当前运行状态不能直接收口，请联系管理员核对审批记录后处理。")
	}
	target := contract.StatusDraft
	if meta.Kind == approval.KindStatusChange {
		target = contract.Status(meta.FromStatus)
		if status == approval.StatusApproved {
			target = contract.Status(meta.TargetStatus)
		}
	} else if status == approval.StatusApproved {
		target = contract.StatusActive
	}
	input := workflows.CompleteApprovalActivityInput{
		ApprovalID: meta.ID, TenantID: meta.TenantID, ContractID: meta.ContractID,
		ActorUserID: actor.UserID, Status: status, Reason: "manual recovery after workflow execution failure",
		WorkflowID: meta.WorkflowID, TargetStatus: target,
	}
	return store.CompleteApproval(ctx, input)
}

func (s *Service) queryApprovalState(ctx context.Context, actor Principal, approvalID string) (approval.Meta, workflows.ApprovalState, error) {
	meta, err := s.Repo.GetApprovalMeta(ctx, actor.TenantID, approvalID)
	if err != nil {
		return approval.Meta{}, workflows.ApprovalState{}, err
	}
	if _, err := s.getApprovalContract(ctx, actor, meta.ContractID); err != nil {
		return approval.Meta{}, workflows.ApprovalState{}, err
	}
	if !actor.Has("approval.view") && !actor.Has("approval.process") && meta.ApplicantUserID != actor.UserID {
		return approval.Meta{}, workflows.ApprovalState{}, ErrForbidden
	}
	encoded, err := s.Temporal.QueryWorkflow(ctx, meta.WorkflowID, meta.RunID, workflows.StateQueryName)
	if err != nil {
		return approval.Meta{}, workflows.ApprovalState{}, fmt.Errorf("%w: query approval workflow %s: %v", ErrApprovalWorkflowUnavailable, meta.WorkflowID, err)
	}
	var state workflows.ApprovalState
	if err := encoded.Get(&state); err != nil {
		return approval.Meta{}, workflows.ApprovalState{}, fmt.Errorf("%w: decode approval workflow %s state: %v", ErrApprovalWorkflowUnavailable, meta.WorkflowID, err)
	}
	return meta, state, nil
}

func (s *Service) getApprovalContract(ctx context.Context, actor Principal, contractID string) (contract.Contract, error) {
	filter, ok := actor.Scope("contract.read")
	if !ok {
		return contract.Contract{}, ErrForbidden
	}
	return s.getContractScoped(ctx, filter, contractID)
}

// ListMyTasks 读取本人审批任务，通知过滤不能扩大受派人与租户范围。
// 参数：ctx 为请求上下文，actor 为主体，limit 为上限，filters 为可选业务坐标。
// 返回值：匹配的本人待办或权限、读取错误。
func (s *Service) ListMyTasks(ctx context.Context, actor Principal, limit int, filters ...approval.ListFilter) ([]approval.Task, error) {
	if !actor.Has("approval.process") {
		return nil, ErrForbidden
	}
	return s.Repo.ListTasks(ctx, actor.TenantID, actor.UserID, limit, filters...)
}

// ListMyApprovals 读取本人发起的审批，或已授权合同上的指定审批。
// 参数：ctx 为上下文，actor 为主体，limit 为上限，filters 为通知业务坐标。
// 返回值：范围内的审批摘要；无合同可见权限时返回禁止访问。
func (s *Service) ListMyApprovals(ctx context.Context, actor Principal, limit int, filters ...approval.ListFilter) ([]approval.Summary, error) {
	if actor.TenantID == "" || actor.UserID == "" {
		return nil, ErrForbidden
	}
	applicant := actor.UserID
	if len(filters) > 0 && filters[0].ContractID != "" {
		if _, err := s.getApprovalContract(ctx, actor, filters[0].ContractID); err != nil {
			return nil, err
		}
		if actor.Has("approval.view") || actor.Has("approval.process") {
			applicant = ""
		}
	}
	return s.Repo.ListApprovals(ctx, actor.TenantID, applicant, limit, filters...)
}

func (s *Service) GetContract(ctx context.Context, actor Principal, id string) (contract.Contract, error) {
	filter, ok := s.contractScope(actor, "contract.read")
	if !ok {
		return contract.Contract{}, ErrForbidden
	}
	item, err := s.getContractScoped(ctx, filter, id)
	item.CanEditDraft = s.CanEditDraft(actor, item)
	return item, err
}

func (s *Service) ListContractLifecycle(ctx context.Context, actor Principal, id string) ([]contract.LifecycleEvent, error) {
	if _, err := s.GetContract(ctx, actor, id); err != nil {
		return nil, err
	}
	return s.Repo.ListContractLifecycle(ctx, actor.TenantID, id)
}

// 合同台账的分页口径：页大小沿用旧 limit 的 1..200 上限，越界回退到 50（与旧
// ListContracts 完全一致，避免旧调用方拿到的窗口突然变化）；页码上限只用于
// 防止深页拖垮数据库和 offset 溢出。
const (
	contractLedgerDefaultLimit = 50
	contractLedgerMaxPageSize  = 200
	contractLedgerMaxPage      = 100000
)

// ListContracts 是合同台账的旧入口，保留原签名与语义：第一页、无类型筛选、不要分页信封。
// 需要 type 筛选或 total 统计的调用方使用 ListContractsPage。
func (s *Service) ListContracts(ctx context.Context, actor Principal, keyword string, status string, limit int) ([]contract.Contract, error) {
	page, err := s.ListContractsPage(ctx, actor, contract.ContractListQuery{Keyword: keyword, Status: status, Limit: limit})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// ListContractsPage 按关键字/状态/类型筛选合同台账并返回分页结果。
// 参数：actor 为已认证主体，query.Offset 从 0 开始，query.Limit 越界时按 contractLedgerDefaultLimit 回退。
// 返回值：页信封（items/total/page/page_size）或权限/仓储错误；items 永不为 nil。
func (s *Service) ListContractsPage(ctx context.Context, actor Principal, query contract.ContractListQuery) (contract.ContractPage, error) {
	filter, ok := s.contractScope(actor, "contract.read")
	if !ok {
		return contract.ContractPage{}, ErrForbidden
	}
	query.Keyword = strings.TrimSpace(query.Keyword)
	query.Status = strings.TrimSpace(query.Status)
	query.Type = strings.TrimSpace(query.Type)
	query.Expired = strings.TrimSpace(query.Expired)
	if query.Limit <= 0 || query.Limit > contractLedgerMaxPageSize {
		query.Limit = contractLedgerDefaultLimit
	}
	if query.Offset < 0 || query.Offset/query.Limit >= contractLedgerMaxPage {
		query.Offset = 0
	}
	// 生产 MySQL 仓储实现 ContractPageRepository：类型筛选、分页和计数都在 SQL 里完成，
	// 数据范围（租户/责任范围）由 applyContractScope 在同一个 where 链上先行收窄。
	if pageRepo, ok := s.Repo.(ContractPageRepository); ok {
		page, err := pageRepo.ListContractsPageScoped(ctx, filter, query)
		if err != nil {
			return contract.ContractPage{}, err
		}
		if page.Items == nil {
			page.Items = []contract.Contract{}
		}
		// 生产仓储已在 COUNT 之后把 offset 收敛到真实 total；这里用同一口径重算信封，
		// 保证不自行收敛的兼容/替身实现也不会把请求页码（如 page=90000）原样回声：
		// 超出末尾时返回空页 + 真实 total + 收敛后的页码。
		offset := contract.ClampContractListOffset(query.Offset, page.Total)
		page.Page, page.PageSize = offset/query.Limit+1, query.Limit
		for i := range page.Items {
			page.Items[i].CanEditDraft = s.CanEditDraft(actor, page.Items[i])
		}
		return page, nil
	}
	// 回退路径：仓储只实现旧方法（替身、兼容实现）时先按旧语义取数，再在内存里补齐
	// 类型筛选与分页。取数窗口覆盖到 offset+limit，且不超过仓储的 200 行上限。
	fetchLimit := query.Offset + query.Limit
	if fetchLimit > contractLedgerMaxPageSize {
		fetchLimit = contractLedgerMaxPageSize
	}
	var (
		items []contract.Contract
		err   error
	)
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		items, err = scoped.ListContractsScoped(ctx, filter, query.Keyword, query.Status, fetchLimit)
	} else {
		if !filter.AllowAll && !filter.AllowSelf && len(filter.OrganizationIDs) == 0 && len(filter.ProjectIDs) == 0 {
			return contract.ContractPage{}, ErrForbidden
		}
		ownerUserID := ""
		if filter.AllowSelf {
			ownerUserID = actor.UserID
		}
		items, err = s.Repo.ListContracts(ctx, actor.TenantID, query.Keyword, ownerUserID, query.Status, fetchLimit)
		if err == nil {
			items = filterContracts(items, filter)
		}
	}
	if err != nil {
		return contract.ContractPage{}, err
	}
	items = filterContractsByType(items, query.Type)
	if expired, ok := query.ExpiredFilter(); ok {
		items = filterContractsByExpiry(items, expired)
	}
	// 回退路径的 total 是「本窗口能看到的行数」（最多 200），所以 offset 只能收敛到它：
	// 否则超范围 offset 会带着一个不存在的页码切空气页，信封与 total 自相矛盾。
	offset := contract.ClampContractListOffset(query.Offset, int64(len(items)))
	page := contractLedgerSlice(items, offset, query.Limit)
	for i := range page {
		page[i].CanEditDraft = s.CanEditDraft(actor, page[i])
	}
	return contract.ContractPage{Items: page, Total: int64(len(items)), Page: offset/query.Limit + 1, PageSize: query.Limit}, nil
}

// filterContractsByType 在内存里按合同类型精确匹配；仅用于没有服务端类型筛选的兼容仓储。
func filterContractsByType(items []contract.Contract, contractType string) []contract.Contract {
	if contractType == "" {
		return items
	}
	result := make([]contract.Contract, 0, len(items))
	for _, item := range items {
		if item.Type == contractType {
			result = append(result, item)
		}
	}
	return result
}

// filterContractsByExpiry 在内存里按「已过期」派生口径筛选，仅用于没有服务端
// 过期谓词的兼容仓储（替身、旧实现）。规则与 contractLedgerFilters 的 SQL 谓词同源：
// 状态属于 contract.ExpiryStatuses 且到期日按北京日历日严格早于今天；
// 到期日为空视为未过期（与前端 isContractExpired 一致）。
// 参数：expired 为 true 取已过期行，false 取其否定。
func filterContractsByExpiry(items []contract.Contract, expired bool) []contract.Contract {
	result := make([]contract.Contract, 0, len(items))
	for _, item := range items {
		isExpired := item.Status.ExpiryTracked() && item.EndDate != nil &&
			businessclock.CalendarDayBefore(*item.EndDate, businessclock.Now())
		if isExpired == expired {
			result = append(result, item)
		}
	}
	return result
}

// contractLedgerSlice 取分页窗口；越界时返回空切片而不是 panic。
func contractLedgerSlice(items []contract.Contract, offset, limit int) []contract.Contract {
	if offset >= len(items) {
		return []contract.Contract{}
	}
	end := offset + limit
	if end > len(items) || end < offset {
		end = len(items)
	}
	return items[offset:end]
}

func (s *Service) ContractDashboard(ctx context.Context, actor Principal) (contract.Dashboard, error) {
	filter, ok := s.contractScope(actor, "contract.read")
	if !ok {
		return contract.Dashboard{}, ErrForbidden
	}
	if s.Repo == nil {
		return contract.Dashboard{}, fmt.Errorf("contract repository is not configured")
	}
	// 看板的“今天”是业务日期：按北京日历日取，再以数据库参数的 UTC 墙钟口径传入仓储
	// （库里的 DATE/DATETIME 列都按 UTC 墙钟保存）。用 UTC 的 now 会把每天 00:00–08:00
	// 的到期判定整体算错一天。
	today := businessclock.CalendarDay(businessclock.Now())
	var (
		dashboard contract.Dashboard
		err       error
	)
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		dashboard, err = scoped.ContractDashboardScoped(ctx, filter, today, 200)
	} else if filter.AllowAll {
		dashboard, err = s.Repo.ContractDashboard(ctx, actor.TenantID, "", today, 200)
	} else if filter.AllowSelf {
		dashboard, err = s.Repo.ContractDashboard(ctx, actor.TenantID, actor.UserID, today, 200)
	} else {
		return contract.Dashboard{}, ErrForbidden
	}
	if err != nil {
		return contract.Dashboard{}, err
	}
	// internal/dashboard 的机器消费方必须能够校验返回数据与请求租户一致，
	// 因此租户标识由应用层基于已认证主体统一写入，不能信任仓储返回值。
	dashboard.TenantID = actor.TenantID
	return dashboard, nil
}

func (s *Service) ListRules(ctx context.Context, actor Principal) ([]approval.Rule, error) {
	if !actor.Has("approval.view") && !actor.Has("approval_rule.manage") {
		return nil, ErrForbidden
	}
	return s.Repo.ListRules(ctx, actor.TenantID)
}

func (s *Service) CreateRule(ctx context.Context, actor Principal, rule approval.Rule) (approval.Rule, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return approval.Rule{}, err
	}
	if !actor.Has("approval_rule.manage") {
		return rule, ErrForbidden
	}
	if err := validateRule(rule); err != nil {
		return rule, err
	}
	rule.ID, rule.TenantID, rule.Version = ulid.Make().String(), actor.TenantID, 1
	if err := s.checkBusinessLicense(ctx); err != nil {
		return approval.Rule{}, err
	}
	if err := s.Repo.CreateRule(ctx, rule, actor.UserID); err != nil {
		return rule, err
	}
	return rule, nil
}

func (s *Service) UpdateRule(ctx context.Context, actor Principal, rule approval.Rule) (approval.Rule, error) {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return approval.Rule{}, err
	}
	if !actor.Has("approval_rule.manage") {
		return rule, ErrForbidden
	}
	if rule.ID == "" || rule.Version == 0 {
		return rule, ErrValidation
	}
	if err := validateRule(rule); err != nil {
		return rule, err
	}
	rule.TenantID = actor.TenantID
	if err := s.checkBusinessLicense(ctx); err != nil {
		return approval.Rule{}, err
	}
	if err := s.Repo.UpdateRule(ctx, rule, actor.UserID); err != nil {
		return rule, err
	}
	rule.Version++
	return rule, nil
}

func (s *Service) DeleteRule(ctx context.Context, actor Principal, id string, version uint64) error {
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	if !actor.Has("approval_rule.manage") {
		return ErrForbidden
	}
	if id == "" || version == 0 {
		return ErrValidation
	}
	if err := s.checkBusinessLicense(ctx); err != nil {
		return err
	}
	return s.Repo.DeleteRule(ctx, actor.TenantID, id, version)
}

// validateRule 用途：执行原审批规则限制并返回安全字段与修正指引。
// 参数：rule 为待新增或修改的审批规则、条件及节点。
// 返回值：规则合法时为空；返回保持 ErrValidation 分类的校验错误。
func validateRule(rule approval.Rule) error {
	if rule.Name == "" || len(rule.Nodes) == 0 {
		return ErrValidation
	}
	if len([]rune(rule.Name)) > 128 {
		return validationFeedback("name", "max", "审批规则名称不能超过 128 个字符，请缩短后保存。")
	}
	if len(rule.Nodes) > approval.MaxRuleNodes {
		return validationFeedback("nodes", "max", fmt.Sprintf("审批规则节点不能超过 %d 个，请减少节点后保存。", approval.MaxRuleNodes))
	}
	if err := rule.Expression.ValidateLimits(); err != nil {
		return validationFeedback("expression", "invalid", "审批条件不符合要求，请检查条件分组、字段、比较方式及取值后保存。")
	}
	if _, err := rule.Expression.Match(approval.Facts{}); err != nil {
		return validationFeedback("expression", "invalid", "审批条件不符合要求，请检查条件分组、字段、比较方式及取值后保存。")
	}
	seen := map[string]bool{}
	for _, node := range rule.Nodes {
		if node.ID == "" || node.Name == "" || node.RoleCode == "" || seen[node.ID] {
			return ErrValidation
		}
		if len([]rune(node.ID)) > 64 || len([]rune(node.Name)) > 128 || len([]rune(node.RoleCode)) > 128 {
			return validationFeedback("nodes", "max", "审批节点标识、名称或角色编码超出长度限制，请缩短名称并重新选择角色。")
		}
		// 当前执行层对规则节点强制或签（any）；为避免“保存成功但运行时降级”，
		// 规则入口只接受空值或 any，显式 all 直接 fail-closed。
		if node.Countersign != "" && node.Countersign != approval.CountersignAny {
			return validationFeedback("nodes", "enum", "当前审批节点仅支持或签，请将会签方式调整为或签后保存。")
		}
		// 0 保持“沿用服务默认时限”的既有语义；显式配置必须在一小时到三十天之间。
		if node.Timeout != 0 && (node.Timeout < approval.MinNodeTimeout || node.Timeout > approval.MaxNodeTimeout) {
			return validationFeedback("nodes", "range", "审批节点处理时限必须在一小时到三十天之间，请调整后保存。")
		}
		seen[node.ID] = true
	}
	return nil
}

// resolveNodes 用途：从权威人员目录解析审批人并保留已有或签限制。
// 参数：ctx 为请求，actor 为可信主体，nodes 为待解析并更新受理人的审批节点。
// 返回值：解析成功为空；缺少审批人、规则不符或人员目录故障时返回错误。
func (s *Service) resolveNodes(ctx context.Context, actor Principal, nodes []approval.Node) error {
	roleCodes := make([]string, 0, len(nodes))
	for _, node := range nodes {
		roleCodes = append(roleCodes, node.RoleCode)
	}
	directory, err := s.loadPersonnel(ctx, actor, unique(roleCodes))
	if err != nil {
		return err
	}
	unresolved := make([]string, 0, len(nodes))
	for i := range nodes {
		if nodes[i].Countersign == approval.CountersignAll {
			// 存量 all 规则也 fail-closed，避免执行层静默降级。
			return validationFeedback("nodes", "enum", "存量审批规则含不支持的会签方式，请改为或签并重新保存后再提交。")
		}
		// 受理人始终从平台当前有效角色重建。有意忽略持久化的
		// 规则受理人 ID，避免人员变化后需要
		// 编辑审批规则。
		nodes[i].AssigneeIDs = approversForRole(directory, nodes[i].RoleCode)
		nodes[i].AssigneeIDs = unique(nodes[i].AssigneeIDs)
		nodes[i].Countersign = approval.CountersignAny
		if nodes[i].ID == "" {
			nodes[i].ID = fmt.Sprintf("node-%d", i+1)
		}
		if len(nodes[i].AssigneeIDs) == 0 {
			unresolved = append(unresolved, nodes[i].RoleCode)
		}
	}
	if len(unresolved) > 0 {
		return &ApprovalAssigneeUnavailableError{RoleCodes: unique(unresolved)}
	}
	return nil
}

func (s *Service) loadPersonnel(ctx context.Context, actor Principal, roleCodes []string) ([]UserReference, error) {
	if s.Personnel == nil {
		return nil, ErrPersonnelDirectoryUnavailable
	}
	directory, err := s.Personnel.ListEligibleUsers(ctx, actor, roleCodes)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPersonnelDirectoryUnavailable, err)
	}
	return directory, nil
}

func defaultNodes() []approval.Node {
	return []approval.Node{
		{ID: "sales-director", Name: "销售总监审批", RoleCode: "sales_director", Countersign: approval.CountersignAny},
		{ID: "tech-director", Name: "技术总监审批", RoleCode: "tech_director", Countersign: approval.CountersignAny},
		{ID: "finance-director", Name: "财务总监审批", RoleCode: "finance_director", Countersign: approval.CountersignAny},
	}
}

func approversForRole(directory []UserReference, roleCode string) []string {
	result := make([]string, 0)
	for _, user := range directory {
		for _, role := range user.Roles {
			if role == roleCode {
				result = append(result, user.UserID)
				break
			}
		}
	}
	return unique(result)
}

// 审批命令目标用户的规模上限：数量与单个用户标识长度都必须有界，
// 否则一次加签/转派命令可以放大审批链与通知扇出。
const (
	maxApprovalCommandTargets      = 20
	maxApprovalCommandTargetLength = 64
)

func validateApprovalProcessTargets(directory []UserReference, targetUserIDs []string) error {
	targets := unique(targetUserIDs)
	if len(targets) == 0 {
		return ErrApprovalTargetForbidden
	}
	eligible := make(map[string]bool, len(directory))
	for _, user := range directory {
		for _, role := range user.Roles {
			if roleCanProcessApproval(role) {
				eligible[user.UserID] = true
				break
			}
		}
	}
	for _, target := range targets {
		if !eligible[target] {
			return ErrApprovalTargetForbidden
		}
	}
	return nil
}

func roleCanProcessApproval(roleCode string) bool {
	switch roleCode {
	case "admin", "sales_director", "tech_director", "finance_director":
		return true
	default:
		return false
	}
}

func (s *Service) taskQueue() string {
	if s.TaskQueue == "" {
		return workflows.TaskQueue
	}
	return s.TaskQueue
}

func (s *Service) getContractScoped(ctx context.Context, filter contract.ScopeFilter, id string) (contract.Contract, error) {
	if scoped, ok := s.Repo.(ScopedRepository); ok {
		return scoped.GetContractScoped(ctx, filter, id)
	}
	item, err := s.Repo.GetContract(ctx, filter.TenantID, id)
	if err != nil {
		return item, err
	}
	if !canAccessContract(filter, item) {
		return contract.Contract{}, ErrForbidden
	}
	return item, nil
}

func (s *Service) contractScope(actor Principal, permission string) (contract.ScopeFilter, bool) {
	filter, ok := actor.Scope(permission)
	if !ok {
		return contract.ScopeFilter{}, false
	}
	// 合同领域纵深防御：普通销售用户始终只能访问
	// 当前身份拥有的合同，即使过期的平台声明
	// 意外携带 APPLICATION/TENANT 全范围。具有更高合同权限的
	// 角色仍按明确签发的范围执行审批。
	if (permission == "contract.read" || permission == "contract.edit") && salesOnly(actor.Roles) {
		filter.AllowAll = false
		filter.AllowSelf = true
		filter.OrganizationIDs = nil
		filter.ProjectIDs = nil
	}
	return filter, true
}

func salesOnly(roles []string) bool {
	found := false
	for _, role := range roles {
		switch role {
		case "admin", "sales_director", "tech_director", "finance_director", "audit_admin":
			return false
		case "sales":
			found = true
		}
	}
	return found
}

func canAccessContract(filter contract.ScopeFilter, item contract.Contract) bool {
	if item.TenantID != filter.TenantID {
		return false
	}
	if filter.AllowAll {
		return true
	}
	return filter.AllowSelf && item.OwnerIdentityID != "" && item.OwnerIdentityID == filter.IdentityID ||
		item.OwnerOrgID != "" && containsString(filter.OrganizationIDs, item.OwnerOrgID) ||
		item.ProjectID != "" && containsString(filter.ProjectIDs, item.ProjectID)
}

func filterContracts(items []contract.Contract, filter contract.ScopeFilter) []contract.Contract {
	result := make([]contract.Contract, 0, len(items))
	for _, item := range items {
		if canAccessContract(filter, item) {
			result = append(result, item)
		}
	}
	return result
}

func containsString(values []string, expected string) bool {
	if expected == "" {
		return false
	}
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}
func unique(values []string) []string {
	seen, result := map[string]bool{}, []string{}
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

var (
	ErrForbidden                             = errors.New("forbidden")
	ErrValidation                            = errors.New("validation failed")
	ErrApprovalTargetForbidden               = errors.New("approval target cannot process contract approvals")
	ErrApprovalAssigneeUnavailable           = errors.New("approval assignee is unavailable")
	ErrPersonnelDirectoryUnavailable         = errors.New("approval personnel directory is unavailable")
	ErrApprovalWorkflowUnavailable           = errors.New("approval workflow is unavailable")
	ErrDetectionCategoryDirectoryUnavailable = errors.New("detection category directory is unavailable")
)

// ApprovalAssigneeUnavailableError 表示审批节点配置的角色在基础平台没有有效成员。
// 这发生在审批实例和合同状态写入之前，是确定性的配置缺失而非结果未知的写入失败；
// HTTP 层必须据此给出“本次未提交”的明确指引，不能按 500 处理并诱发重复提交。
type ApprovalAssigneeUnavailableError struct {
	RoleCodes []string
}

func (e *ApprovalAssigneeUnavailableError) Error() string {
	return "no active platform user has role " + strings.Join(e.RoleCodes, ",")
}

func (e *ApprovalAssigneeUnavailableError) Unwrap() error { return ErrApprovalAssigneeUnavailable }
