package service

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/yeying-community/warehouse/internal/domain/group"
	"github.com/yeying-community/warehouse/internal/domain/notification"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/repository"
	"go.uber.org/zap"
)

type NotificationService struct {
	repo                 repository.NotificationRepository
	userRepo             user.Repository
	groupRepo            repository.GroupRepository
	emailEnabled         bool
	quotaEmailTemplateID string
	quotaWarnThreshold   float64
	logger               *zap.Logger
}

type NotificationEmailPublisher interface {
	PublishNotification(ctx context.Context, event NotificationEmailEvent) error
}

type NotificationEmailEvent = notification.EmailEvent

type AnnouncementInput struct {
	RecipientRole   string
	TargetUsernames []string
	Title           string
	Content         string
	Severity        string
	ActionURL       string
}

func NewNotificationService(repo repository.NotificationRepository, userRepo user.Repository, logger *zap.Logger) *NotificationService {
	return &NotificationService{
		repo:                 repo,
		userRepo:             userRepo,
		quotaEmailTemplateID: "warehouse-storage-quota-warning",
		quotaWarnThreshold:   80,
		logger:               logger,
	}
}

func (s *NotificationService) SetGroupRepository(groupRepo repository.GroupRepository) {
	if s == nil {
		return
	}
	s.groupRepo = groupRepo
}

func (s *NotificationService) SetQuotaEmailEnabled(enabled bool) {
	if s == nil {
		return
	}
	s.emailEnabled = enabled
}

func (s *NotificationService) SetQuotaEmailTemplateID(templateID string) {
	if s == nil || strings.TrimSpace(templateID) == "" {
		return
	}
	s.quotaEmailTemplateID = strings.TrimSpace(templateID)
}

func (s *NotificationService) SetQuotaNotificationThresholdPercent(threshold float64) {
	if s == nil || threshold <= 0 || threshold > 100 {
		return
	}
	s.quotaWarnThreshold = threshold
}

func (s *NotificationService) ListForUser(ctx context.Context, u *user.User, limit int) ([]*notification.Notification, error) {
	if s == nil || s.repo == nil || u == nil {
		return nil, nil
	}
	if err := s.EnsureGroupInviteNotifications(ctx, u); err != nil {
		return nil, err
	}
	return s.repo.ListForUser(ctx, u.ID, limit)
}

func (s *NotificationService) ListForCurrentUser(ctx context.Context, u *user.User, includeAdmin bool, limit int) ([]*notification.Notification, error) {
	items, err := s.ListForUser(ctx, u, limit)
	if err != nil {
		return nil, err
	}
	if !includeAdmin {
		return items, nil
	}
	adminItems, err := s.ListForAdmin(ctx, limit)
	if err != nil {
		return nil, err
	}
	return mergeNotificationsByCreatedAt(limit, items, adminItems), nil
}

func (s *NotificationService) ListForAdmin(ctx context.Context, limit int) ([]*notification.Notification, error) {
	if s == nil || s.repo == nil {
		return nil, nil
	}
	return s.repo.ListForRole(ctx, notification.RecipientRoleAdmin, limit)
}

func (s *NotificationService) UnreadCountForUser(ctx context.Context, u *user.User) (int, error) {
	if s == nil || s.repo == nil || u == nil {
		return 0, nil
	}
	if err := s.EnsureGroupInviteNotifications(ctx, u); err != nil {
		return 0, err
	}
	return s.repo.UnreadCountForUser(ctx, u.ID)
}

func (s *NotificationService) UnreadCountForCurrentUser(ctx context.Context, u *user.User, includeAdmin bool) (int, error) {
	count, err := s.UnreadCountForUser(ctx, u)
	if err != nil {
		return 0, err
	}
	if !includeAdmin {
		return count, nil
	}
	adminCount, err := s.UnreadCountForAdmin(ctx)
	if err != nil {
		return 0, err
	}
	return count + adminCount, nil
}

func (s *NotificationService) UnreadCountForAdmin(ctx context.Context) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	return s.repo.UnreadCountForRole(ctx, notification.RecipientRoleAdmin)
}

func (s *NotificationService) MarkReadForUser(ctx context.Context, u *user.User, ids []string) error {
	if s == nil || s.repo == nil || u == nil {
		return nil
	}
	return s.repo.MarkReadForUser(ctx, u.ID, ids)
}

func (s *NotificationService) MarkReadForCurrentUser(ctx context.Context, u *user.User, includeAdmin bool, ids []string) error {
	if err := s.MarkReadForUser(ctx, u, ids); err != nil {
		return err
	}
	if includeAdmin {
		return s.MarkReadForAdmin(ctx, ids)
	}
	return nil
}

func (s *NotificationService) MarkAllReadForUser(ctx context.Context, u *user.User) error {
	if s == nil || s.repo == nil || u == nil {
		return nil
	}
	return s.repo.MarkAllReadForUser(ctx, u.ID)
}

func (s *NotificationService) MarkAllReadForCurrentUser(ctx context.Context, u *user.User, includeAdmin bool) error {
	if err := s.MarkAllReadForUser(ctx, u); err != nil {
		return err
	}
	if includeAdmin {
		return s.MarkAllReadForAdmin(ctx)
	}
	return nil
}

func (s *NotificationService) EnsureGroupInviteNotifications(ctx context.Context, u *user.User) error {
	if s == nil || s.repo == nil || s.groupRepo == nil || u == nil || strings.TrimSpace(u.WalletAddress) == "" {
		return nil
	}
	members, err := s.groupRepo.ListVisibleMembers(ctx, u.ID, u.WalletAddress)
	if err != nil {
		return err
	}
	for _, member := range members {
		if !isPendingInviteForUser(u, member) {
			continue
		}
		groupName := ""
		inviterName := ""
		grp, err := s.groupRepo.GetVisibleGroupByID(ctx, u.ID, u.WalletAddress, member.GroupID)
		if err == nil && grp != nil {
			groupName = grp.Name
			if s.userRepo != nil {
				if inviter, findErr := s.userRepo.FindByID(ctx, grp.UserID); findErr == nil && inviter != nil {
					inviterName = displayUserName(inviter)
				}
			}
		}
		if err := s.upsertGroupInvite(ctx, u.ID, inviterName, groupName, member.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *NotificationService) NotifyGroupInvite(ctx context.Context, inviter *user.User, member *group.Member, groupName string) {
	if s == nil || s.repo == nil || s.userRepo == nil || inviter == nil || member == nil || strings.TrimSpace(member.WalletAddress) == "" {
		return
	}
	target, err := s.userRepo.FindByWalletAddress(ctx, member.WalletAddress)
	if err != nil || target == nil || target.ID == inviter.ID {
		return
	}
	if err := s.upsertGroupInvite(ctx, target.ID, displayUserName(inviter), groupName, member.ID); err != nil && s.logger != nil {
		s.logger.Warn("failed to create group invite notification",
			zap.String("member_id", member.ID),
			zap.Error(err))
	}
}

func (s *NotificationService) DismissGroupInvite(ctx context.Context, u *user.User, memberID string) {
	if s == nil || s.repo == nil || u == nil {
		return
	}
	if err := s.repo.DismissByActionURLForUser(ctx, u.ID, groupInviteActionURL(memberID)); err != nil && s.logger != nil {
		s.logger.Warn("failed to dismiss group invite notification",
			zap.String("member_id", memberID),
			zap.Error(err))
	}
}

func mergeNotificationsByCreatedAt(limit int, groups ...[]*notification.Notification) []*notification.Notification {
	total := 0
	for _, group := range groups {
		total += len(group)
	}
	merged := make([]*notification.Notification, 0, total)
	for _, group := range groups {
		for _, item := range group {
			if item != nil {
				merged = append(merged, item)
			}
		}
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].CreatedAt.After(merged[j].CreatedAt)
	})
	if limit > 0 && len(merged) > limit {
		return merged[:limit]
	}
	return merged
}

func (s *NotificationService) MarkReadForAdmin(ctx context.Context, ids []string) error {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.MarkReadForRole(ctx, notification.RecipientRoleAdmin, ids)
}

func (s *NotificationService) MarkAllReadForAdmin(ctx context.Context) error {
	if s == nil || s.repo == nil {
		return nil
	}
	return s.repo.MarkAllReadForRole(ctx, notification.RecipientRoleAdmin)
}

func (s *NotificationService) GetPreferences(ctx context.Context, u *user.User) ([]notification.Preference, error) {
	defaults := defaultPreferences()
	if s == nil || s.repo == nil || u == nil {
		return defaults, nil
	}
	stored, err := s.repo.GetPreferences(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	byType := make(map[string]bool, len(stored))
	for _, item := range stored {
		byType[item.Type] = item.Enabled
	}
	for i := range defaults {
		if enabled, ok := byType[defaults[i].Type]; ok {
			defaults[i].Enabled = enabled
		}
	}
	return defaults, nil
}

func (s *NotificationService) SetPreference(ctx context.Context, u *user.User, notificationType string, enabled bool) error {
	if s == nil || s.repo == nil || u == nil {
		return nil
	}
	notificationType = strings.TrimSpace(notificationType)
	if !isKnownPreferenceType(notificationType) {
		return fmt.Errorf("unsupported notification type: %s", notificationType)
	}
	return s.repo.SetPreference(ctx, u.ID, notificationType, enabled)
}

func (s *NotificationService) CreateAnnouncement(ctx context.Context, input AnnouncementInput) (int, error) {
	if s == nil || s.repo == nil {
		return 0, nil
	}
	title := strings.TrimSpace(input.Title)
	content := strings.TrimSpace(input.Content)
	if title == "" {
		return 0, fmt.Errorf("title is required")
	}
	if content == "" {
		return 0, fmt.Errorf("content is required")
	}
	severity := strings.TrimSpace(input.Severity)
	if severity == "" {
		severity = notification.SeverityInfo
	}
	role := strings.TrimSpace(input.RecipientRole)
	if role == "" {
		role = notification.RecipientRoleAll
	}

	switch role {
	case notification.RecipientRoleAdmin:
		if err := s.repo.Create(ctx, notification.New(notification.CreateInput{
			RecipientRole: notification.RecipientRoleAdmin,
			Type:          notification.TypeAdminNotice,
			Title:         title,
			Content:       content,
			Severity:      severity,
			ActionURL:     input.ActionURL,
		})); err != nil {
			return 0, err
		}
		return 1, nil
	case notification.RecipientRoleAll:
		users, err := s.userRepo.List(ctx)
		if err != nil {
			return 0, err
		}
		count := 0
		for _, target := range users {
			if target == nil {
				continue
			}
			if err := s.createForUserIfEnabled(ctx, target.ID, notification.CreateInput{
				RecipientUserID: target.ID,
				RecipientRole:   notification.RecipientRoleUser,
				Type:            notification.TypeAdminNotice,
				Title:           title,
				Content:         content,
				Severity:        severity,
				ActionURL:       input.ActionURL,
			}); err != nil {
				return count, err
			}
			count++
		}
		return count, nil
	case notification.RecipientRoleUser:
		count := 0
		seen := make(map[string]struct{}, len(input.TargetUsernames))
		for _, username := range input.TargetUsernames {
			username = strings.TrimSpace(username)
			if username == "" {
				continue
			}
			if _, ok := seen[username]; ok {
				continue
			}
			seen[username] = struct{}{}
			target, err := s.userRepo.FindByUsername(ctx, username)
			if err != nil {
				return count, err
			}
			if err := s.createForUserIfEnabled(ctx, target.ID, notification.CreateInput{
				RecipientUserID: target.ID,
				RecipientRole:   notification.RecipientRoleUser,
				Type:            notification.TypeAdminNotice,
				Title:           title,
				Content:         content,
				Severity:        severity,
				ActionURL:       input.ActionURL,
			}); err != nil {
				return count, err
			}
			count++
		}
		if count == 0 {
			return 0, fmt.Errorf("target usernames are required")
		}
		return count, nil
	default:
		return 0, fmt.Errorf("unsupported recipient role: %s", role)
	}
}

func (s *NotificationService) NotifyShareCreated(ctx context.Context, owner *user.User, itemID, itemName, itemPath string, targetUsers []repository.UserShareAudience, allUsers bool) {
	if s == nil || s.repo == nil || owner == nil {
		return
	}
	title := "收到新的定向分享"
	content := fmt.Sprintf("%s 向你分享了 %s", owner.Username, displayShareName(itemName, itemPath))
	actionURL := "#shared-with-me"
	if allUsers {
		users, err := s.userRepo.List(ctx)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("failed to list users for share notification",
					zap.String("share_id", itemID),
					zap.Error(err))
			}
			return
		}
		for _, target := range users {
			if target == nil || target.ID == owner.ID {
				continue
			}
			s.upsertForUserIfEnabled(ctx, target.ID, notification.CreateInput{
				RecipientUserID: target.ID,
				RecipientRole:   notification.RecipientRoleUser,
				Type:            notification.TypeShare,
				Title:           title,
				Content:         content,
				Severity:        notification.SeverityInfo,
				ActionURL:       actionURL,
				DedupeKey:       "share:user:" + itemID + ":" + target.ID,
			})
		}
		return
	}
	seen := make(map[string]struct{}, len(targetUsers))
	for _, target := range targetUsers {
		userID := strings.TrimSpace(target.TargetUserID)
		if userID == "" || userID == owner.ID {
			continue
		}
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		s.upsertForUserIfEnabled(ctx, userID, notification.CreateInput{
			RecipientUserID: userID,
			RecipientRole:   notification.RecipientRoleUser,
			Type:            notification.TypeShare,
			Title:           title,
			Content:         content,
			Severity:        notification.SeverityInfo,
			ActionURL:       actionURL,
			DedupeKey:       "share:user:" + itemID + ":" + userID,
		})
	}
}

func (s *NotificationService) upsertGroupInvite(ctx context.Context, userID, inviterName, groupName, memberID string) error {
	inviterName = strings.TrimSpace(inviterName)
	groupName = strings.TrimSpace(groupName)
	if groupName == "" {
		groupName = "未命名分组"
	}
	content := fmt.Sprintf("你被邀请加入分组「%s」，请确认是否加入。", groupName)
	if inviterName != "" {
		content = fmt.Sprintf("%s 邀请你加入分组「%s」，请确认是否加入。", inviterName, groupName)
	}
	memberID = strings.TrimSpace(memberID)
	if userID == "" || memberID == "" {
		return nil
	}
	return s.upsert(ctx, notification.CreateInput{
		RecipientUserID: userID,
		RecipientRole:   notification.RecipientRoleUser,
		Type:            notification.TypeGroupInvite,
		Title:           "收到分组邀请",
		Content:         content,
		Severity:        notification.SeverityInfo,
		ActionURL:       groupInviteActionURL(memberID),
		DedupeKey:       fmt.Sprintf("group:invite:%s:%s", memberID, userID),
	})
}

func displayUserName(u *user.User) string {
	if u == nil {
		return ""
	}
	if name := strings.TrimSpace(u.Username); name != "" {
		return name
	}
	return strings.TrimSpace(u.WalletAddress)
}

func isPendingInviteForUser(u *user.User, member *group.Member) bool {
	if u == nil || member == nil || group.NormalizeMemberStatus(member.Status) != group.MemberStatusPending {
		return false
	}
	userWallet := strings.TrimSpace(u.WalletAddress)
	memberWallet := strings.TrimSpace(member.WalletAddress)
	return userWallet != "" && memberWallet != "" && strings.EqualFold(userWallet, memberWallet)
}

func groupInviteActionURL(memberID string) string {
	return "#group-invite:" + strings.TrimSpace(memberID)
}

// EnsureUserQuotaNotification re-reads the account under a short transaction.
// An old HTTP response or a delayed worker must never roll an episode back.
func (s *NotificationService) EnsureUserQuotaNotification(ctx context.Context, userID string) error {
	return s.repo.SyncQuota(ctx, userID, s.planQuota)
}

func (s *NotificationService) quotaSeverity(u *user.User) string {
	if u.Quota <= 0 {
		return ""
	}
	if u.UsedSpace >= u.Quota {
		return notification.SeverityError
	}
	if float64(u.UsedSpace)/float64(u.Quota)*100 >= s.quotaNotificationThreshold() {
		return notification.SeverityWarning
	}
	return ""
}

func (s *NotificationService) planQuota(state repository.QuotaState) repository.QuotaPlan {
	u := state.User
	severity := s.quotaSeverity(u)
	if severity == "" {
		return repository.QuotaPlan{}
	}
	percent := float64(u.UsedSpace) / float64(u.Quota) * 100
	title, adminTitle := "存储额度接近上限", "用户额度接近上限"
	if severity == notification.SeverityError {
		title, adminTitle = "存储额度已超额", "用户额度已超额"
	}
	key := state.Key
	fresh := key == "" || state.Severity != severity
	if fresh {
		key = newQuotaNotificationDedupeKey(u.ID, severity)
	}
	in := notification.CreateInput{
		RecipientUserID: u.ID, RecipientRole: notification.RecipientRoleUser,
		Type: notification.TypeQuota, Title: title,
		Content:  fmt.Sprintf("当前已使用 %.2f%%，请清理文件或联系管理员调整额度。", percent),
		Severity: severity, ActionURL: quotaActionURL(), DedupeKey: key,
	}
	plan := repository.QuotaPlan{Key: key, Admin: notification.New(notification.CreateInput{
		RecipientRole: notification.RecipientRoleAdmin, Type: notification.TypeQuota,
		Title: adminTitle, Content: fmt.Sprintf("用户 %s 当前已使用 %.2f%%。", u.Username, percent),
		Severity: severity, ActionURL: "#admin-quota", DedupeKey: strings.Replace(key, "quota:user:", "quota:admin:", 1),
	})}
	if state.InboxEnabled {
		plan.Inbox = notification.New(in)
	}
	if fresh && s.emailEnabled && quotaEmailSubject(u) != "" {
		plan.Email = s.quotaEmail(u, in, u.Quota, u.UsedSpace)
	}
	return plan
}

func quotaActionURL() string {
	return "#quota"
}

func newQuotaNotificationDedupeKey(userID, severity string) string {
	return fmt.Sprintf("quota:user:%s:%s:%s", strings.TrimSpace(userID), strings.TrimSpace(severity), uuid.NewString())
}

func quotaEmailEventID(dedupeKey string) string {
	parts := strings.Split(strings.TrimSpace(dedupeKey), ":")
	if len(parts) >= 5 {
		return fmt.Sprintf("warehouse-storage-quota-%s-%s-%s", parts[2], parts[3], strings.ReplaceAll(parts[4], ".", ""))
	}
	return "warehouse-storage-quota-" + strings.NewReplacer(":", "-", ".", "").Replace(strings.TrimSpace(dedupeKey))
}

func (s *NotificationService) quotaNotificationThreshold() float64 {
	if s == nil || s.quotaWarnThreshold <= 0 || s.quotaWarnThreshold > 100 {
		return 80
	}
	return s.quotaWarnThreshold
}

func (s *NotificationService) quotaEmail(u *user.User, input notification.CreateInput, quotaValue, used int64) *notification.EmailEvent {
	recipient := quotaEmailSubject(u)
	remaining := quotaValue - used
	if remaining < 0 {
		remaining = 0
	}
	overage := used - quotaValue
	if overage < 0 {
		overage = 0
	}
	usagePercent := float64(used) / float64(quotaValue) * 100
	storageUnit := quotaEmailStorageUnit(quotaValue)
	payload := map[string]any{
		"emailTemplateId":   s.quotaEmailTemplateID,
		"appName":           "Warehouse",
		"unit":              storageUnit,
		"usedStorage":       formatStorageSize(used, storageUnit),
		"storageQuota":      formatStorageSize(quotaValue, storageUnit),
		"remainingStorage":  formatStorageSize(remaining, storageUnit),
		"overageStorage":    formatStorageSize(overage, storageUnit),
		"usagePercent":      fmt.Sprintf("%.2f", usagePercent),
		"accountId":         recipient,
		"usedStorageBytes":  used,
		"storageQuotaBytes": quotaValue,
	}
	return &notification.EmailEvent{
		EventID:       quotaEmailEventID(input.DedupeKey),
		Type:          "warehouse.storage.quota.warning",
		Source:        "warehouse",
		Channels:      []string{"public-warehouse"},
		Recipients:    []string{recipient},
		Title:         input.Title,
		Body:          input.Content,
		Level:         input.Severity,
		SubjectType:   "warehouse_user",
		SubjectID:     u.ID,
		Payload:       payload,
		Persist:       true,
		EmailRequired: true,
	}
}

func formatGiB(value int64) string {
	return fmt.Sprintf("%.2f", float64(value)/(1024*1024*1024))
}

func quotaEmailStorageUnit(quotaValue int64) string {
	if quotaValue > 0 && quotaValue < 1024*1024*1024 {
		return "MiB"
	}
	return "GiB"
}

func formatStorageSize(value int64, unit string) string {
	switch unit {
	case "MiB":
		return fmt.Sprintf("%.2f", float64(value)/(1024*1024))
	default:
		return formatGiB(value)
	}
}

func quotaEmailSubject(u *user.User) string {
	if u == nil {
		return ""
	}
	if did := strings.ToLower(strings.TrimSpace(u.IdentityDID)); strings.HasPrefix(did, "did:yeying:") {
		return did
	}
	return strings.ToLower(strings.TrimSpace(u.WalletAddress))
}

func (s *NotificationService) createForUserIfEnabled(ctx context.Context, userID string, input notification.CreateInput) error {
	if !s.preferenceEnabled(ctx, userID, input.Type) {
		return nil
	}
	return s.repo.Create(ctx, notification.New(input))
}

func (s *NotificationService) upsertForUserIfEnabled(ctx context.Context, userID string, input notification.CreateInput) error {
	if !s.preferenceEnabled(ctx, userID, input.Type) {
		return nil
	}
	return s.upsert(ctx, input)
}

func (s *NotificationService) upsert(ctx context.Context, input notification.CreateInput) error {
	item := notification.New(input)
	if err := s.repo.UpsertByDedupeKey(ctx, item); err != nil {
		if s.logger != nil {
			s.logger.Warn("failed to save notification",
				zap.String("type", item.Type),
				zap.String("dedupe_key", item.DedupeKey),
				zap.Error(err))
		}
		return err
	}
	return nil
}

func (s *NotificationService) preferenceEnabled(ctx context.Context, userID, notificationType string) bool {
	if s == nil || s.repo == nil || userID == "" || notificationType == "" {
		return true
	}
	items, err := s.repo.GetPreferences(ctx, userID)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("failed to load notification preferences",
				zap.String("user_id", userID),
				zap.Error(err))
		}
		return true
	}
	for _, item := range items {
		if item.Type == notificationType {
			return item.Enabled
		}
	}
	return true
}

func defaultPreferences() []notification.Preference {
	items := make([]notification.Preference, 0, len(notification.PreferenceTypes))
	for _, itemType := range notification.PreferenceTypes {
		items = append(items, notification.Preference{
			Type:    itemType,
			Enabled: true,
		})
	}
	return items
}

func isKnownPreferenceType(itemType string) bool {
	for _, known := range notification.PreferenceTypes {
		if known == itemType {
			return true
		}
	}
	return false
}

func displayShareName(name, itemPath string) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	itemPath = strings.TrimSpace(itemPath)
	if itemPath == "" {
		return "文件"
	}
	parts := strings.Split(strings.TrimRight(itemPath, "/"), "/")
	return parts[len(parts)-1]
}
