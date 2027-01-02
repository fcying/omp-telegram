package i18n

type taskMessages struct {
	SubmissionUncertain Message
}

type sessionMessages struct {
	Label                Message
	RestoreFailed        Message
	DefaultModelFallback Message
	AutoNameFailed       Message
}

type queueMessages struct {
	Full      Message
	AlbumFull Message
}

type languageMessages struct {
	Changed            Message
	Current            Message
	SaveFailed         Message
	CommandDescription Message
}

type contextMessages struct {
	Command, Help, Title, Unavailable               Message
	System, Instructions, Skills, Builtin, Custom   Message
	User, Assistant, Thinking, Calls, Output, Other Message
	Buffer, Free                                    Message
}

type deliveryMessages struct {
	Counts        Message
	OldestPending Message
	Head          Message
	RetryIn       Message
	Ready         Message
	Sending       Message
	Idle          Message
	Uncertain     Message
	Global        Message
}

// Msg is the complete typed catalog. Each entry keeps both languages together.
var Msg = struct {
	Task                      taskMessages
	Session                   sessionMessages
	Queue                     queueMessages
	Language                  languageMessages
	Delivery                  deliveryMessages
	Context                   contextMessages
	AskCustom                 Message
	AskConfirm                Message
	AskBack                   Message
	AskInput                  Message
	AskEmpty                  Message
	AskDefault                Message
	AskPlaceholder            Message
	AskPrefill                Message
	AskQuestion               Message
	AskOptions                Message
	AskChoice                 Message
	AskSubmission             Message
	AskEmptyValue             Message
	AskNoSelection            Message
	AskExpired                Message
	AskTextRequired           Message
	AskReplyReceived          Message
	AskFormInvalid            Message
	AskFormPatternUnsupported Message
	AskDisplayFailed          Message
	AskUnconfirmed            Message

	Output                                                                    Message
	ResultSummary                                                             Message
	Applying                                                                  Message
	AutoresearchActiveResearchRootManagedUntilOffStopRound                    Message
	AutoresearchDisableNotConfirmedQueuedWorkPaused                           Message
	AutoresearchModeDisabled                                                  Message
	AutoresearchModeEnabledNoActiveResearchRoot                               Message
	CandidateSession                                                          Message
	AppendFormat                                                              Message
	ID                                                                        Message
	NormalInputLockedUseMigrateRecoverOldRestoreSource                        Message
	RuntimeStatus                                                             Message
	StatusArgsPreset                                                          Message
	Page                                                                      Message
	Role                                                                      Message
	AppendStatus                                                              Message
	ModelSwitchedThinkingUnavailableRuntimeClosed                             Message
	ModelSwitchedThinkingUnavailable                                          Message
	ThinkingChangedQueryUnavailableRuntimeClosed                              Message
	ThinkingChangedQueryUnavailable                                           Message
	UseElsewhere                                                              Message
	Pinned                                                                    Message
	DiskFreeGiB                                                               Message
	DiskFreeMiB                                                               Message
	UncertainCount                                                            Message
	NamedSessionIdentity                                                      Message
	Setting                                                                   Message
	NotSupportedBridgeBecauseCanMoveSessionWorkspaceUse                       Message
	PageWorkspace                                                             Message
	EarlierOmitted                                                            Message
	More                                                                      Message
	RecentToolOutcome                                                         Message
	RunningTool                                                               Message
	AutoresearchNotAvailableCurrentNativeExtensionCatalogNoCommand            Message
	SessionDeleteNotSupportedBridgeBecauseDeletesActiveSession                Message
	HostResultDeliveryFailedRuntimeClosed                                     Message
	HostResultDeliveryFailedRuntimeClosedTaskUncertain                        Message
	HostToolResultCouldNotDeliveredOmpTaskOutcome                             Message
	NamedWorkspaceCannotSymbolicLink                                          Message
	PreviousSessionStartStillUncertainUseCloseBeforeStarting                  Message
	RequestedSessionStartInterruptedBeforeOmpIdentitySavedOutcome             Message
	AbortOutcomeUncertainActiveTaskWillNotReplayedAutomatically               Message
	AbortRequestedQueuedPromptsCleared                                        Message
	AbortRequestedCurrentTaskQueuedPromptsWillContinue                        Message
	AlbumContainsTooManyItems                                                 Message
	AlbumCouldNotPrepared                                                     Message
	OMPSessionStillStartingRestoredWorkspaceWaitOperationFinish               Message
	IdleInstanceRequired                                                      Message
	InstanceAlreadyRunningUseNewFreshSessionCloseBefore                       Message
	AnotherBindingDeletionPendingTryAgainLater                                Message
	Args                                                                      Message
	AssistantOutputBudgetExceeded                                             Message
	AssistantOutputBudgetExceededSessionKept                                  Message
	AttachmentCouldNotPrepared                                                Message
	AttachmentDeliveryFailedWillNotReplayedAutomatically                      Message
	AttachmentDeliveryUncertainWillNotReplayedAutomatically                   Message
	AutoresearchAdmissionInterruptedTaskOutcomeUncertainWillNotReplayed       Message
	AutoresearchClearCompleted                                                Message
	AutoresearchClearCouldNotConfirmedRuntimeClosedQueuedWork                 Message
	AutoresearchClearRequiresIdleInstanceEmptyQueueStopResearch               Message
	AutoresearchClearCanceledBecauseInstanceNoLongerIdleCommand               Message
	AutoresearchCommandCompletionCouldNotConfirmedWillNotReplayed             Message
	AutoresearchControlCompletionCouldNotConfirmedTaskOutcomeUncertain        Message
	AutoresearchControlCanceledOutcomeUncertainNoControlWillReplayed          Message
	AutoresearchControlInterruptedWillNotReplayedAutomatically                Message
	AutoresearchControlsMustSentDirectlyClearAlsoRequiresConfirmation         Message
	AutoresearchCouldNotConfirmedDisabledQueuedWorkPaused                     Message
	AutoresearchCouldNotConfirmedDisabledRuntimeClosedQueuedWork              Message
	AutoresearchEndedInterruptedFailedRoundWillNotReplayedAutomatically       Message
	AutoresearchCheckTimedOut                                                 Message
	AutoresearchModeCouldNotConfirmedNoWaitingInputSubmitted                  Message
	AutoresearchModeCouldNotConfirmedCurrentOrdinaryTaskLeft                  Message
	AutoresearchModeCouldNotConfirmedOldTaskInterruptedWill                   Message
	AutoresearchModeDisabledOldResearchTaskNotReplayed                        Message
	AutoresearchModeAlreadyDisabledCurrentOrdinaryTaskLeftRunning             Message
	AutoresearchOutputExceededBridgeResourceBudgetOutcomeUncertainWill        Message
	AutoresearchSettlementCouldNotConfirmedTaskOutcomeUncertainWill           Message
	AutoresearchForciblyInterruptedTaskOutcomeUncertainWillNotReplayed        Message
	AutoresearchInterruptedFailedOutcomeUncertainWillNotReplayedAutomatically Message
	Autoresearch                                                              Message
	BindingChanged                                                            Message
	BindingChangedBusyUseBindingsRefresh                                      Message
	BindingChangedUseBindingsRefresh                                          Message
	BindingDeletionUnavailableTryAgainLater                                   Message
	BindingBusyTryAgainLater                                                  Message
	BindingBusyTryAgainWhenTaskQueueIdle                                      Message
	BotAPIUnavailable                                                         Message
	Cancel                                                                    Message
	CancelledWithDetail                                                       Message
	Canceled                                                                  Message
	CancelledQueuedTask                                                       Message
	CannotAccessNamedWorkspace                                                Message
	CannotAccessProjectPath                                                   Message
	CannotCreateMigrationOperationID                                          Message
	CannotCreateBindingListMenu                                               Message
	CannotCreateNativeSelectionMenuDialogCanceled                             Message
	CannotCreateQueueMenu                                                     Message
	CannotCreateSessionSelectionMenu                                          Message
	CannotCreateWorkingDirectoryExistingInstanceStillRunning                  Message
	CannotDetermineAbsoluteUserHomeDirectory                                  Message
	CannotDetermineWorkingDirectoryUseNewNameProjectPath                      Message
	CannotExportInactiveSessionWhenOmpUsesCustomSession                       Message
	CannotVerifyPickerExportInCustomSessionDir                                Message
	ExportCommittedBindingOnly                                                Message
	CannotObtainOmpSessionIdentityWorkingDirectoryInstanceClosed              Message
	CannotQueryOmpThinkingConfigurationInstanceClosed                         Message
	CannotReadOMPSCycleRolesConfigurationUseModel                             Message
	CannotRegisterTelegramAttachmentDeliveryInstanceClosed                    Message
	CannotResolveProjectPath                                                  Message
	CannotRestoreSourceSessionMigrationNotStarted                             Message
	CheckingMigrationPrerequisites                                            Message
	ChooseCycleRoleModelProviderModel                                         Message
	ChooseThinkingLevelCurrentEffectiveLevelOMPMayAdjust                      Message
	ChooseOMPCycleRoleCurrentModel                                            Message
	ChooseOption                                                              Message
	ToggleNativeFastMode                                                      Message
	ChoosePinOmpSessionWorkingDirectory                                       Message
	ChooseThinkingLevelSession                                                Message
	ClearAutoresearch                                                         Message
	ClearAutoresearchNativeClearCanHardResetTrackedFiles                      Message
	Close                                                                     Message
	CloseChooseBindingDeletion                                                Message
	CloseOmpKeepWorkspaceSession                                              Message
	Closed                                                                    Message
	CommandsUnknownUnsupportedSourceNotSupportedBridgeNoCommand               Message
	CompactContextWhileIdle                                                   Message
	GoalCommand                                                               Message
	GoalUsage                                                                 Message
	GoalNotActive                                                             Message
	GoalPaused                                                                Message
	GoalBudget                                                                Message
	ThinkingAuto                                                              Message
	ThinkingPersistent                                                        Message
	NoThinkingLevels                                                          Message
	ThinkingConfiguredEffective                                               Message
	TodoProgress                                                              Message
	HandoffLocalEmpty                                                         Message
	PlanReset                                                                 Message
	PlanChoiceConfirmed                                                       Message
	PlanPreviewOutside                                                        Message
	PlanConflict                                                              Message
	PlanPreview                                                               Message
	PlanPreviewPrompt                                                         Message
	PlanPreviewSend                                                           Message
	PlanPreviewFailed                                                         Message
	PlanPreviewChanged                                                        Message
	GoalTokensUsed                                                            Message
	GoalTokensRemaining                                                       Message
	GoalTimeUsed                                                              Message
	StatusModelPreset                                                         Message
	StatusAutoCompact                                                         Message
	StatusPrepareCompact                                                      Message
	StatusTodoPlan                                                            Message
	StatusGoal                                                                Message
	StatusGoalActive                                                          Message
	StatusGoalLimited                                                         Message
	StatusGoalComplete                                                        Message
	StatusGoalDropped                                                         Message
	StatusFastUnsupported                                                     Message
	StatusResearchUnknown                                                     Message
	StatusExtendedContext                                                     Message
	StatusAdvisor                                                             Message
	StatusAdvisorCount                                                        Message
	StatusComputerActive                                                      Message
	GuidedGoalCommand                                                         Message
	LoopCommand                                                               Message
	HelpLoop                                                                  Message
	LoopStatus                                                                Message
	LoopRemaining                                                             Message
	LoopOff                                                                   Message
	LoopUnavailable                                                           Message
	ManagedDirect                                                             Message
	BackgroundTans                                                            Message
	NativeRunFailed                                                           Message
	GoalIdleRequired                                                          Message
	GoalUnavailable                                                           Message
	GoalAlreadyPaused                                                         Message
	GoalRejected                                                              Message
	GoalDisabled                                                              Message
	GoalPlanMode                                                              Message
	GoalNoTools                                                               Message
	GoalScopeChanged                                                          Message
	GoalOutcomeUncertain                                                      Message
	GoalNone                                                                  Message
	GoalStatus                                                                Message
	GoalDropped                                                               Message
	GoalNotPaused                                                             Message
	GoalNoRun                                                                 Message
	GoalStoppedContinuing                                                     Message
	CompactingContext                                                         Message
	Compacting                                                                Message
	CompactionCompletedContext                                                Message
	CompactionFailedOutcomeUncertainInstanceClosedWillResumeOn                Message
	CompactionCanceledInstanceClosedWillResumeOnNextRequest                   Message
	Config                                                                    Message
	Confirm                                                                   Message
	ConfirmationRequired                                                      Message
	Confirmed                                                                 Message
	Connected                                                                 Message
	CouldNotCloseBindingsMenuTapCloseAgain                                    Message
	CouldNotCloseQueueMenuTapCloseAgain                                       Message
	CurrentOMPArgumentPresetAsteriskMarksCurrentPresetChoose                  Message
	Database                                                                  Message
	Delete                                                                    Message
	DeleteFailed                                                              Message
	DeleteOmpSessionTitleIDDeletesSavedOMPSession                             Message
	DeleteUnavailable                                                         Message
	Deleted                                                                   Message
	Deleting                                                                  Message
	DiagnosticsAlreadyRunning                                                 Message
	DiagnosticsTimedOutRunDoctorAgain                                         Message
	DiagnosticsUnavailableRunDoctorAgain                                      Message
	Disk                                                                      Message
	Export                                                                    Message
	ExportOmpSessionExportHtmlSessionId                                       Message
	ExportOmpSession                                                          Message
	ExtensionCommandsNotSupportedBridgeBecauseTheyCanChange                   Message
	FAIL                                                                      Message
	FailedCheckSessionStateNoSessionDeleted                                   Message
	FailedCloseSavedBinding                                                   Message
	FailedCreateWorkingDirectory                                              Message
	FailedDeleteOmpSessionUseResumeCheckStatusBefore                          Message
	FailedDeleteSavedBinding                                                  Message
	FailedDisplaySavedBindingsUseBindingsTryAgain                             Message
	FailedDisplayNativeSelectionMenuDialogCanceled                            Message
	FailedDisplayQueueUseQueueTryAgain                                        Message
	FailedDisplaySessionSelectionMenuUseTryAgain                              Message
	FailedReadModelSettings                                                   Message
	FailedReadPinnedSessions                                                  Message
	FailedReadSavedBindings                                                   Message
	FailedReadSessionBinding                                                  Message
	FailedReadSessionState                                                    Message
	FailedReadSession                                                         Message
	FailedResumeOmpStartupOutcomeUncertainUseCloseBefore                      Message
	FailedResumeReleasedOMPSessionNoPromptSubmitted                           Message
	FailedSaveOMPArgumentPresetSelection                                      Message
	FailedSaveSessionBindingInstanceClosed                                    Message
	FailedSaveStartupIntent                                                   Message
	FailedSendConfirmationOperationCanceled                                   Message
	FailedStartOmpStartupOutcomeUncertainUseCloseBefore                       Message
	StartupTimeoutPendingConfirm                                              Message
	StartupTimeoutPendingUI                                                   Message
	StartupOutcomeUnconfirmedUseClose                                         Message
	FailedUpdatePinnedSessions                                                Message
	ChooseBindingDeletion                                                     Message
	FormatLine                                                                Message
	HandoffCanceledWithoutResultInstanceClosedWillResumeOn                    Message
	HandoffCompleted                                                          Message
	HandoffFailedOutcomeUncertainInstanceClosedWillResumeOn                   Message
	HandoffRequested                                                          Message
	HandoffResultCouldNotConfirmedInstanceClosedWillResume                    Message
	Inbox                                                                     Message
	InvalidWorkingDirectory                                                   Message
	InvalidWorkingDirectoryExistingInstanceStillRunning                       Message
	ListSavedBindingsBindingsOld                                              Message
	MainChat                                                                  Message
	MigrateContextMigrateRecoverOldSessionIdSessionFile                       Message
	MoveCurrentSessionWorkspace                                               Message
	WorkspaceMoveCompleted                                                    Message
	WorkspaceMoveSharedSession                                                Message
	WorkspaceMoveUnconfirmed                                                  Message
	WorkspaceMoveRejected                                                     Message
	WorkspaceMoveNoChange                                                     Message
	WorkspaceMoveRequiresIdleTopic                                            Message
	WorkspaceMoveAlreadySubmittedCannotStop                                   Message
	MigrationCompleteWorkspaceSessionOldSessionPreservedCanRestored           Message
	MigrationExplicitlyRecoveredWorkspaceSession                              Message
	MigrationOnlyAllowedWhenTasksQueueSessionControlsAll                      Message
	MigrationUnresolvedInputNeitherQueuedNorSubmittedUseStatus                Message
	MigrationStartedHandoffMayTakeUpSBindingWill                              Message
	MigrationUnresolved                                                       Message
	MigrationUnresolvedOperationPhaseSourceSession                            Message
	MigrationNotConfirmedRuntimeStoppedBindingMigrationLockPreserved          Message
	MigrationNotStartedCheckOmpTelegramMigrateV1Extension                     Message
	ModelRoleNotSaved                                                         Message
	ModelSwitched                                                             Message
	NameOmpSessionNameTitle                                                   Message
	RenameTelegramTopicTitle                                                  Message
	TopicTitleRequiresTopic                                                   Message
	TopicTitleRenamePending                                                   Message
	TopicTitleRenameAccepted                                                  Message
	TopicTitleRenameFailed                                                    Message
	TopicTitleRenameUnconfirmed                                               Message
	NativeCommandCompletionCouldNotConfirmedTaskOutcomeUncertain              Message
	NativeCommandDiscoveryUnavailableWaitingSlashCommandsNotSubmitted         Message
	NativeCommandFailedBeforeProducingConfirmedResultTaskOutcome              Message
	NativeControlUnavailable                                                  Message
	NativeControlUnconfirmed                                                  Message
	NativeDiagnosticNotificationOmitted                                       Message
	NativeOmpSessionListingFailed                                             Message
	NewSessionNewNameProjectPath                                              Message
	Next                                                                      Message
	NoActiveTaskQueuedPromptsCleared                                          Message
	NoCycleRolesConfiguredOMPUseModelProviderModel                            Message
	NoInstanceRunningConversationStartNewNameProjectPath                      Message
	NoInstanceRunningGlobalUncertainRecordsUseResumeRestore                   Message
	NoSavedConversationBindings                                               Message
	NoWorkingDirectorySelectedUseNewNamePathResume                            Message
	OK                                                                        Message
	OMPArgumentPresetChangedUseResumeAgain                                    Message
	OMPBinary                                                                 Message
	OMPDidNotReportThinkingLevelSession                                       Message
	OMPDidNotReportResultingThinkingLevelChangeCould                          Message
	OMPDoesNotSupportNativeCommandDiscoverySlashInput                         Message
	OMPAlreadyStarting                                                        Message
	OMPStarting                                                               Message
	OMPStartingTryAgainAfterReady                                             Message
	OMPNativeCommand                                                          Message
	OnlyBindingAnotherConversationWithoutPendingStartCanDeleted               Message
	Open                                                                      Message
	Outbox                                                                    Message
	PageChanged                                                               Message
	Pin                                                                       Message
	PreparingAttachment                                                       Message
	Preset                                                                    Message
	Previous                                                                  Message
	Processing                                                                Message
	Assistant                                                                 Message
	PromptExceedsOmpRPCFrameLimitNoTaskSubmitted                              Message
	PromptNotSubmittedSessionStayedBusy                                       Message
	ProvideOldFullSessionIDAbsolutePathNewJSONL                               Message
	QueueRunningPending                                                       Message
	QueuePromptAfterCurrentTask                                               Message
	QueuedAlbum                                                               Message
	QueuedAttachment                                                          Message
	QueuedTask                                                                Message
	Received                                                                  Message
	RecentTools                                                               Message
	Released                                                                  Message
	ReplyTruncated                                                            Message
	Result                                                                    Message
	RetryingAutomatically                                                     Message
	RunNativeHandoffHandoffInstructions                                       Message
	RunOmpReviewReviewArguments                                               Message
	RunSafeDiagnostics                                                        Message
	BtwCommand, HelpBtw, BtwBusy, BtwRunning                                  Message
	BtwCancel, BtwCancelled, BtwInterrupted                                   Message
	BtwUnavailable, BtwFailed, BtwUncertain, BtwExpired, BtwNotRunning        Message
	BtwHistory, BtwEmpty, BtwContinue, BtwSuggestion, BtwSteer, BtwClose      Message
	BtwRetrySteer, BtwAccepted, BtwSaveFailed, BtwCancelUnconfirmed           Message
	CheckBridgeVersion                                                        Message
	HelpUpdate                                                                Message
	UpdateCheckPending                                                        Message
	UpdateCheckFailed                                                         Message
	UpdateVersions                                                            Message
	UpdateAvailable                                                           Message
	UpdateCurrent                                                             Message
	UpdateAhead                                                               Message
	UpdateDevelopment                                                         Message
	Running                                                                   Message
	ThinkingPhase                                                             Message
	ThinkingSummary                                                           Message
	ToolRunningPhase                                                          Message
	RunningTools                                                              Message
	Runtime                                                                   Message
	SQLiteCheckUnavailable                                                    Message
	SQLiteQuickCheckFailed                                                    Message
	SavedBindingDeletedWorkspaceNativeOMPSessionHistoryPreserved              Message
	BindingOnly                                                               Message
	BindingAndSession                                                         Message
	SavedBindingAndSessionDeleted                                             Message
	BindingSessionDeleteFailed                                                Message
	BindingSessionDeletePathConflict                                          Message
	BindingSessionMissingReferencesCleared                                    Message
	BindingSessionMissingPathConflict                                         Message
	BindingSessionMissingUnconfirmed                                          Message
	BindingSessionMissingCleanupFailed                                        Message
	BindingSessionFilePath                                                    Message
	BindingSessionIdentityUnavailable                                         Message
	SavedBindingsPage                                                         Message
	SavedBindingsOldestFirstPage                                              Message
	SavedOmpSessions                                                          Message
	SelectOMPArgumentPresetArgsNumber                                         Message
	ArgumentPresetSelected                                                    Message
	NamedArgumentPresetSelected                                               Message
	ArgumentPresetApplied                                                     Message
	ArgumentPresetApplyFailed                                                 Message
	ArgumentPresetIdleCheckFailed                                             Message
	ArgumentPresetSessionNotDurable                                           Message
	Selected                                                                  Message
	SelectedID                                                                Message
	SendAutoresearchDirectlyUsingCurrentNativeExtensionCommandNot             Message
	SessionHTMLExportFailed                                                   Message
	SessionHTMLExportTimedOut                                                 Message
	SessionDeletedButFailedClearReferences                                    Message
	SessionDeletedButAliasReferencesUnverified                                Message
	SessionDeletionReportedButNotVerified                                     Message
	SessionDeleted                                                            Message
	SessionExportFailed                                                       Message
	SessionExportTooLargeSendThroughTelegram                                  Message
	SessionMigrationUnresolved                                                Message
	SessionMigrationUnresolvedCannotCreateSwitchBindings                      Message
	SessionMigrationUnresolvedExportUnavailableUseMigrateRecoverFirst         Message
	SessionMigrationUnresolvedSessionSelectionExportUnavailableUseMigrate     Message
	MigrationUnresolvedCannotDeleteBinding                                    Message
	MigrationUnresolvedCannotDeleteOtherBinding                               Message
	SessionMigrationUnresolvedUseMigrateRecoverRecoverExplicitly              Message
	SessionNamed                                                              Message
	SettingsChangeInterruptedResultCouldNotConfirmed                          Message
	ShowCancelPendingBridgeTasks                                              Message
	ShowSessionModelContextSpeedQueue                                         Message
	CommandHelp                                                               Message
	StartNewOmpSessionExistingFilesSessionHistoryWill                         Message
	Starting                                                                  Message
	StateChangedDuringDiagnosticsRunDoctorAgain                               Message
	StatusValue                                                               Message
	SteeringFailedCurrentTaskMayNotIncludeInstruction                         Message
	SteeringOutcomeUncertainWillNotReplayedAutomatically                      Message
	SteeringStateCouldNotConfirmedTaskOutcomeUncertainWill                    Message
	SteeringInterruptedTaskOutcomeUncertainWillNotReplayedAutomatically       Message
	Stop                                                                      Message
	StopTaskClearQueue                                                        Message
	Stopping                                                                  Message
	Storage                                                                   Message
	SubmissionFailedOutcomeUncertainTaskWillNotReplayedAutomatically          Message
	TaskNoLongerQueued                                                        Message
	TaskCancelledBeforeCompletion                                             Message
	Telegram                                                                  Message
	AbortRequestFailed                                                        Message
	InstanceLimitReached                                                      Message
	AutoresearchControlStillLoadingNoCommandSubmitted                         Message
	ConfirmationCouldNotDeliveredOmpStateUncertainWillNot                     Message
	ConversationBecameBusyUseResumeAgainWhenIdle                              Message
	ConversationBusyUseAgainAfterTaskQueueFinish                              Message
	InstanceClosedSessionPreserved                                            Message
	MigrationOperationStillRunningUseStopStopRuntimeBefore                    Message
	ModelSelectionUnavailableOpenModelChooseAgain                             Message
	ModelSwitchCouldNotConfirmedUseStatusCheckActual                          Message
	NumberOptionsUnsupportedDialogCanceled                                    Message
	OmpRequestFailedTaskOutcomeUncertainWillNotReplayed                       Message
	OmpSessionOperationStillLoading                                           Message
	OmpSessionOperationStillLoadingWaitFinish                                 Message
	PreviousRecoveryProcessStillExitingWaitReapedBeforeExplicitly             Message
	ProjectPathMustAccessibleDirectory                                        Message
	QueuedNativeCommandNoLongerAvailableCanceledNotSent                       Message
	SkillAliasUnavailable                                                     Message
	CommandAliasAmbiguous                                                     Message
	ResumedSessionDidNotMatchRequestedOmpSessionID                            Message
	SavedBindingChangedUseAgain                                               Message
	SavedBindingChangedUseBindingsRefresh                                     Message
	SavedBindingChangedUseExportAgain                                         Message
	SavedBindingChangedUseResumeAgain                                         Message
	SavedOmpSessionFileWorkingDirectoryUnavailableSoStartup                   Message
	SavedSessionDeletedUsedElsewhereNoOMPProcessStarted                       Message
	SelectedSessionNotWorkingDirectory                                        Message
	SessionListChangedUseResumeAgain                                          Message
	SessionNameChangeCouldNotConfirmedUseStatusCheck                          Message
	SessionOperationStillLoading                                              Message
	SessionStartedButTelegramTopicTitleCouldNotUpdated                        Message
	ThinkingLevelChangeCouldNotConfirmedOpenThinkingCheck                     Message
	ThinkingSelectionUnavailableOpenThinkingChooseAgain                       Message
	WorkingDirectoryUnavailableNoSessionsLoaded                               Message
	WorkspaceRootMustAbsolutePath                                             Message
	ThereNoUnresolvedMigration                                                Message
	ThinkingLevel                                                             Message
	ThinkingLevelOMPAdjustedRequestedLevel                                    Message
	ActionExpired                                                             Message
	BotSupportsPrivateChatsTelegramTopicsGroupsUseInside                      Message
	OmpSessionAlreadyActiveConversation                                       Message
	OmpSessionAlreadySelectedRuntimeReleased                                  Message
	OmpSessionUnavailableAlreadyUseAnotherConversation                        Message
	SavedSessionUseAnotherConversationRunStatusThereClose                     Message
	SessionActiveAnotherConversationCloseInstanceFirst                        Message
	SessionActiveIdentityStillRestoredWaitWorkFinishBefore                    Message
	SessionAlreadyRunningAnotherConversationCloseInstanceFirstUse             Message
	SessionDeletedTryAgainAfterOperationFinishes                              Message
	SessionCurrentlyActiveAnotherConversationCloseInstanceBeforeExporting     Message
	SessionCurrentlyActiveProcessedAnotherConversationOperationNoDeletion     Message
	SessionCurrentlyActiveProcessedAnotherConversationNoDeletionStarted       Message
	SessionCurrentlyActiveProcessedConversationNoDeletionStartedStop          Message
	SessionCurrentlyExportedTryAgainAfterExportFinishes                       Message
	TooManyCycleRolesTelegramMenuUseModelProvider                             Message
	Tools                                                                     Message
	Topic                                                                     Message
	Unpin                                                                     Message
	Untitled                                                                  Message
	Update                                                                    Message
	CommandUsage                                                              Message
	InvalidPresetNumber                                                       Message
	HelpUnknown                                                               Message
	HelpDeliveryFailed                                                        Message
	HelpPending                                                               Message
	HelpFollowup                                                              Message
	HelpQueue                                                                 Message
	HelpReview                                                                Message
	HelpClose                                                                 Message
	HelpName                                                                  Message
	HelpTitle                                                                 Message
	HelpThinking                                                              Message
	HelpCompact                                                               Message
	HelpHandoff                                                               Message
	HelpHelp                                                                  Message
	HelpNew                                                                   Message
	HelpStop                                                                  Message
	HelpGoal                                                                  Message
	HelpResume                                                                Message
	HelpArgs                                                                  Message
	HelpExport                                                                Message
	HelpBindings                                                              Message
	HelpModel                                                                 Message
	HelpFast                                                                  Message
	HelpMove                                                                  Message
	HelpMigrate                                                               Message
	HelpLang                                                                  Message
	UseMigrateRecoverOldRestoreSourceSession                                  Message
	UseSingleWorkspaceNameAbsoluteProjectPathPath                             Message
	UseWorkspaceNameAbsoluteProjectPathPath                                   Message
	WARN                                                                      Message
	WaitCurrentSessionExportFinishBeforeChangingName                          Message
	WaitCurrentSessionExportFinish                                            Message
	WaitCurrentTaskQueueFinishBeforeChangingModelSettings                     Message
	WaitCurrentTaskQueueFinishBeforeDeletingSession                           Message
	WaitCurrentTaskQueueFinishBeforeExporting                                 Message
	WaitCurrentTaskQueueFinishBeforeHandoff                                   Message
	WaitCurrentTaskQueueFinishBeforeSelectingSession                          Message
	WaitCurrentTaskFinishBeforeChangingModelSettings                          Message
	Workspace                                                                 Message
	WorkspacePathsCannotContainControlCharacters                              Message
	DetailedStatus                                                            Message
	StatusModelSettings                                                       Message
	StatusContext                                                             Message
	StatusActivity                                                            Message
	StatusRunning                                                             Message
	StatusCompacting                                                          Message
	StatusIdle                                                                Message
	StatusUnknownActivity                                                     Message
	AlbumNoAttachments                                                        Message
	UnsupportedAlbumMember                                                    Message
	AttachmentTooLarge                                                        Message
	AttachmentMissingFileIDExceedsMBDownloadLimit                             Message
	AutoresearchSessionActiveAnotherConversation                              Message
	AutoresearchSessionDeletedUsedElsewhere                                   Message
	CannotCreateAttachmentDirectory                                           Message
	CannotMarkAttachmentDirectory                                             Message
	CannotOpenAttachmentDirectory                                             Message
	CannotOpenIncomingAttachmentDirectory                                     Message
	CannotPersistAttachmentPreparationMarker                                  Message
	CannotReadDownloadedAttachment                                            Message
	CannotSaveIncomingAttachmentSessionOwner                                  Message
	Completed                                                                 Message
	RuntimeConnected                                                          Message
	CountUnavailable                                                          Message
	DataDirectoryNotWritable                                                  Message
	DirectoryUnavailable                                                      Message
	ExecutableCheckFailed                                                     Message
	Failed                                                                    Message
	Fast                                                                      Message
	FreeSpaceUnavailable                                                      Message
	High                                                                      Message
	InconsistentInternalRuntimeState                                          Message
	InvalidRuntimeConfiguration                                               Message
	Low                                                                       Message
	Max                                                                       Message
	Medium                                                                    Message
	Minimal                                                                   Message
	Unavailable                                                               Message
	New                                                                       Message
	No                                                                        Message
	NoneSelected                                                              Message
	NotSelected                                                               Message
	Off                                                                       Message
	OmpDidNotRestoreSavedSessionFileInstanceClosed                            Message
	OmpDidNotRestoreSavedSessionIdentityInstanceClosed                        Message
	OmpEndedWithoutConfirmedTextResultTaskOutcomeUncertain                    Message
	OmpOutputLimitReached                                                     Message
	OmpExitedDuringAutoresearchTaskOutcomeUncertainWillNot                    Message
	OmpExitedWhileSteeringTaskOutcomeUncertainWillNot                         Message
	OmpExitedTaskOutcomeUncertainWillNotReplayedAutomatically                 Message
	OmpNoSavedSessionsWorkingDirectory                                        Message
	OmpIdleButNoConfirmedTerminalResultReceivedTask                           Message
	OmpIdleButSteeringCompletionCouldNotConfirmedTask                         Message
	OmpReadyWorkspaceSession                                                  Message
	OmpRejectedCompaction                                                     Message
	OmpRejectedHandoff                                                        Message
	OmpReportedTaskFailedBeforeProducingConfirmedResultReason                 Message
	OmpReportedTaskFailedBeforeProducingConfirmedResultTask                   Message
	OmpReportedTaskRateLimitedModelProviderTaskOutcome                        Message
	OmpReturnedUnsupportedSessionID                                           Message
	OmpSelectedDifferentWorkingDirectoryInstanceClosed                        Message
	OmpSNativeSteeringQueueRemainedIdleTooLong                                Message
	OmpTelegramDiagnostics                                                    Message
	On                                                                        Message
	RuntimeReleased                                                           Message
	ReleasedSessionFileUnavailable                                            Message
	Resume                                                                    Message
	SavedAutoresearchOwnerUnavailableRestoreSessionFileWorkingDirectory       Message
	SavedAutoresearchSessionUnavailableRestoreSessionFileWorkingDirectory     Message
	SavedSessionFileUnavailable                                               Message
	SessionHistoryNotPersistedYet                                             Message
	ResearchInstanceLimitReached                                              Message
	Unknown                                                                   Message
	Xhigh                                                                     Message
	Yes                                                                       Message
	GatewayRestartedWhilePreviousTaskActiveInterruptedNotResubmitted          Message
	FollowupButton                                                            Message
	FollowupPrompt                                                            Message
	FollowupQueued                                                            Message
	FollowupExpired                                                           Message
	FollowupContentRequired                                                   Message
	TextInputClosed                                                           Message
	ActionUnavailable                                                         Message
}{
	AskCustom:                 message("Custom answer", "自定义答案"),
	AskConfirm:                message("Confirm selection", "确认选择"),
	AskBack:                   message("Back to options", "返回选项"),
	AskInput:                  message("Reply to this message with your answer. Use the Ask buttons to cancel or return to options when available.", "请回复此消息输入答案. 使用 Ask 按钮取消, 或在有返回选项按钮时返回."),
	AskEmpty:                  message("Submit empty", "提交空值"),
	AskDefault:                message("Use default", "使用完整默认值"),
	AskPlaceholder:            message("Placeholder preview (hint only, not a default):", "占位提示预览 (仅提示, 非默认值):"),
	AskPrefill:                message("Default preview (button submits the full original value):", "默认值预览 (按钮提交完整原值):"),
	AskQuestion:               message("Question", "问题"),
	AskOptions:                message("Options", "选项"),
	AskChoice:                 message("Your choice", "你的选择"),
	AskSubmission:             message("Submitted", "本次提交"),
	AskEmptyValue:             message("Empty string (0 characters)", "空字符串 (0 个字符)"),
	AskNoSelection:            message("(none)", "(未选择)"),
	AskExpired:                message("This Ask input is unavailable or expired. No answer or prompt was submitted.", "此 Ask 输入已失效或不可用. 未提交答案或新任务."),
	AskTextRequired:           message("Reply with text, or use the empty-value button when available. This question has not been answered.", "请回复文本, 或在有提交空值按钮时使用该按钮. 当前问题尚未回答."),
	AskReplyReceived:          message("Reply received.", "已收到回复."),
	AskDisplayFailed:          message("Could not display the native question. The dialog was cancelled.", "无法显示原生问题. 已取消该对话."),
	AskFormInvalid:            message("This value does not meet the form requirements. Try again.", "输入内容不符合表单要求, 请重试."),
	AskFormPatternUnsupported: message("This form uses a validation pattern the bridge cannot support. The dialog was cancelled.", "该表单包含 Bridge 不支持的校验表达式. 已取消对话."),
	AskUnconfirmed:            message("The native dialog outcome is uncertain. The runtime was closed and the answer will not be replayed automatically.", "原生对话结果不确定. 已关闭 runtime, 不会自动重放答案."),
	FollowupButton:            message("Follow-up", "后续输入"),
	FollowupPrompt:            message("Reply with text, a photo, a video or a file, with an optional caption. It will be queued as a separate task without interrupting the current task. This input request expires in 10 minutes.", "请回复文字, 图片, 视频或文件, 可附带说明. 内容将作为独立任务排队, 不会打断当前任务. 此输入请求十分钟后过期."),
	FollowupQueued:            message("Follow-up queued.", "后续消息已入队."),
	FollowupExpired:           message("This follow-up input request is unavailable or expired. No message was submitted. Open a new Follow-up request or use /followup <message>.", "此后续输入请求已失效或过期. 未提交消息. 请重新点击后续输入或使用 /followup <消息>."),
	FollowupContentRequired:   message("Reply with nonempty text, a photo, a video or a file to queue a follow-up. This request has not been consumed.", "请回复非空文字, 图片, 视频或文件以加入后续任务队列. 此请求尚未消费."),
	TextInputClosed:           message("Text input closed.", "文字输入已结束."),
	ActionUnavailable:         message("This shortcut is unavailable or expired. No command was submitted. Use the command directly or an unused button on a completed reply.", "此快捷操作不可用或已过期. 未提交命令. 请直接发送命令, 或使用已完成回复中尚未使用的按钮."),
	Task: taskMessages{
		SubmissionUncertain: message("Root submission could not be confirmed while steering. The task outcome is uncertain and will not be replayed automatically.", "引导期间无法确认初始提交. 任务结果不确定, 不会自动重放."),
	},
	Session: sessionMessages{
		Label:                message("Session", "会话"),
		RestoreFailed:        message("Cannot restore the saved omp session. Its session file or working directory is unavailable. No replacement session was created; use /resume to select a session.", "无法恢复已保存的 omp 会话. 会话文件或工作目录不可用. 未创建替代会话; 使用 /resume 选择会话."),
		DefaultModelFallback: message("The saved model is unavailable. The session was restored with the OMP default model.", "保存的模型不可用. 已使用 OMP 默认模型恢复会话."),
		AutoNameFailed:       message("Automatic session naming was skipped because its state could not be saved. Your task result is saved and the session remains available. Naming will be checked again after the next successful ordinary task.", "自动命名状态保存失败, 已跳过本次命名. 任务结果已保存, Session 仍可使用. 下一次普通任务成功后会重新检查."),
	},
	Queue: queueMessages{
		Full:      message("The queue is full. This message was not submitted.", "队列已满. 此消息未提交."),
		AlbumFull: message("The queue is full. This album was not submitted.", "队列已满. 此相册未提交."),
	},
	Language: languageMessages{
		Changed:            message("Global language set to English.", "已将全局语言设为中文."),
		Current:            message("Global language: %s. Use /lang en for English or /lang zh for Chinese.", "全局语言: %s. 使用 /lang en 切换英文, /lang zh 切换中文."),
		SaveFailed:         message("Failed to save the language preference. The language was not changed.", "无法保存语言设置. 语言未更改."),
		CommandDescription: message("Set global language", "设置全局语言"),
	},
	Delivery: deliveryMessages{
		Counts:        message("pending %d, sending %d", "等待 %d, 发送中 %d"),
		OldestPending: message("Oldest pending: %s", "最早等待: %s"),
		Head:          message("Head: %s", "队首: %s"),
		RetryIn:       message("Waiting for retry (%s)", "等待重试 (%s)"),
		Ready:         message("Ready to send", "等待发送"),
		Sending:       message("Sending for %s", "发送中, 已持续 %s"),
		Idle:          message("Idle", "空闲"),
		Uncertain:     message("Uncertain: %d", "结果不确定: %d"),
		Global:        message("Global outbox: pending %d, sending %d, uncertain %d", "全局发件箱: 等待 %d, 发送中 %d, 结果不确定 %d"),
	},

	Output:        message("**Output:**\n", "**输出:**\n"),
	ResultSummary: message("\nResult: %s", "\n结果: %s"),
	Applying:      message("\nApplying...", "\n正在应用..."),
	AutoresearchActiveResearchRootManagedUntilOffStopRound: message("\nAutoresearch: active (until off or Stop)", "\n自动研究: 运行中 (直到关闭或停止)"),
	AutoresearchDisableNotConfirmedQueuedWorkPaused:        message("\nAutoresearch: disable not confirmed; queued work paused.", "\n自动研究: 尚未确认已禁用; 排队任务已暂停."),
	AutoresearchModeDisabled:                               message("\nAutoresearch: off", "\n自动研究: 关闭"),
	AutoresearchModeEnabledNoActiveResearchRoot:            message("\nAutoresearch: on (idle)", "\n自动研究: 开启 (空闲)"),
	CandidateSession: message("\nCandidate session: %s", "\n候选会话: %s"),
	AppendFormat:     message("\nFormat: %s", "\n格式: %s"),
	ID:               message("\nID: %s\n", "\nID: %s\n"),
	NormalInputLockedUseMigrateRecoverOldRestoreSource: message("\nNormal input is locked. Use /migrate recover old to restore the source session, or /migrate recover <session-id or absolute file path> to verify a candidate. No session will be recreated automatically.", "\n普通输入已锁定. 使用 /migrate recover old 恢复源会话, 或 /migrate recover <session-id 或绝对文件路径> 核验候选. 不会自动重新创建会话."),
	RuntimeStatus:    message("OMP: %s | %s", "OMP: %s | %s"),
	StatusArgsPreset: message("\nNext args: %s", "\n下次启动参数: %s"),
	Page:             message("\nPage %d/%d", "\n第 %d/%d 页"),
	Role:             message("\nRole: %s", "\n角色: %s"),
	AppendStatus:     message("\nStatus: %s", "\n状态: %s"),
	ModelSwitchedThinkingUnavailableRuntimeClosed: message("\nThinking: n/a\nThe model switch succeeded, but the follow-up thinking query failed and the runtime was closed. The session was kept open.", "\n思考: 不可用\n模型切换成功, 但后续思考设置查询失败, 运行时已关闭. 会话保持打开."),
	ModelSwitchedThinkingUnavailable:              message("\nThinking: n/a\nThe model switch succeeded, but the follow-up thinking query failed.", "\n思考: 不可用\n模型切换成功, 但后续思考设置查询失败."),
	ThinkingChangedQueryUnavailableRuntimeClosed:  message("\nThinking: n/a\nThe thinking level change succeeded, but the follow-up thinking query failed and the runtime was closed. The session was kept open.", "\n思考: 不可用\n思考级别修改成功, 但后续思考设置查询失败, 运行时已关闭. 会话保持打开."),
	ThinkingChangedQueryUnavailable:               message("\nThinking: n/a\nThe thinking level change succeeded, but the follow-up thinking query failed.", "\n思考: 不可用\n思考级别修改成功, 但后续思考设置查询失败."),
	UseElsewhere:                                  message(" [in use elsewhere]", " [其他对话正在使用]"),
	Pinned:                                        message(" [pinned]", " [已置顶]"),
	DiskFreeGiB:                                   message("%.1f GiB free", "可用 %.1f GiB"),
	DiskFreeMiB:                                   message("%d MiB free", "可用 %d MiB"),
	UncertainCount:                                message("%d uncertain", "%d 条结果不确定"),
	NamedSessionIdentity:                          message("%s\nSession ID: %s", "%s\n会话 ID: %s"),
	Setting:                                       message("%s (setting: %s)", "%s (设置: %s)"),
	NotSupportedBridgeBecauseCanMoveSessionWorkspaceUse: message("%s is not supported by the bridge because it can move the session or workspace. Use /new or /resume instead.", "桥接器不支持 %s, 因为它可能移动会话或工作区. 请改用 /new 或 /resume."),
	PageWorkspace:     message("%s | Page %d/%d\nWorkspace: %s\n\n", "%s | 第 %d/%d 页\n工作目录: %s\n\n"),
	EarlierOmitted:    message("(%d earlier omitted)", "(已省略之前的 %d 个)"),
	More:              message("- %d more", "- 另有 %d 个"),
	RecentToolOutcome: message("- %s: %s (%s)", "- %s: %s (%s)"),
	RunningTool:       message("- %s: running", "- %s: 运行中"),
	AutoresearchNotAvailableCurrentNativeExtensionCatalogNoCommand: message("/autoresearch is not available from the current native extension catalog. No command was submitted.", "当前原生扩展目录中没有可用的 /autoresearch. 未提交命令."),
	SessionDeleteNotSupportedBridgeBecauseDeletesActiveSession:     message("/session delete is not supported by the bridge because it deletes the active session. Use /close, then the /resume picker Delete control instead.", "桥接器不支持 /session delete, 因为它会删除当前会话. 请先使用 /close, 再使用 /resume 选择器中的删除按钮."),
	HostResultDeliveryFailedRuntimeClosed:                          message("A host tool result could not be delivered to omp. The instance was closed.", "无法将主机工具结果传递给 omp. 实例已关闭."),
	HostResultDeliveryFailedRuntimeClosedTaskUncertain:             message("A host tool result could not be delivered to omp. The instance was closed; the task outcome is uncertain and will not be replayed automatically.", "无法将主机工具结果传递给 omp. 实例已关闭; 任务结果不确定, 不会自动重放."),
	HostToolResultCouldNotDeliveredOmpTaskOutcome:                  message("A host tool result could not be delivered to omp. The task outcome is uncertain and will not be replayed automatically.", "无法将主机工具结果传递给 omp. 任务结果不确定, 不会自动重放."),
	NamedWorkspaceCannotSymbolicLink:                               message("A named workspace cannot be a symbolic link.", "命名工作区不能是符号链接."),
	PreviousSessionStartStillUncertainUseCloseBeforeStarting:       message("A previous session start is still uncertain. Use /close before starting another session.", "上次会话启动的结果仍不确定. 请先使用 /close 再启动其他会话."),
	RequestedSessionStartInterruptedBeforeOmpIdentitySavedOutcome:  message("A requested %s session start was interrupted before omp identity was saved. The outcome is uncertain. Use /close to cancel it, then use /new or /resume explicitly.", "请求的 %s 会话启动在保存 omp 标识前中断. 结果不确定. 使用 /close 取消, 然后显式使用 /new 或 /resume."),
	AbortOutcomeUncertainActiveTaskWillNotReplayedAutomatically:    message("Abort outcome is uncertain. The active task will not be replayed automatically.", "中止结果不确定. 活动任务不会自动重放."),
	AbortRequestedQueuedPromptsCleared:                             message("Abort requested and queued prompts cleared.", "已请求中止并清空排队提示词."),
	AbortRequestedCurrentTaskQueuedPromptsWillContinue:             message("Abort requested for the current task. Queued prompts will continue.", "已请求中止当前任务. 排队提示词将继续执行."),
	AlbumContainsTooManyItems:                                      message("Album contains too many items.", "相册包含的项目过多."),
	AlbumCouldNotPrepared:                                          message("Album could not be prepared: %s", "无法准备相册: %s"),
	OMPSessionStillStartingRestoredWorkspaceWaitOperationFinish:    message("An OMP session is still starting or being restored in this workspace. Wait for that operation to finish before deleting.", "此工作目录中仍有 OMP 会话正在启动或恢复. 请等待操作完成后再删除."),
	IdleInstanceRequired:                                           message("An idle instance is required.", "需要空闲实例."),
	InstanceAlreadyRunningUseNewFreshSessionCloseBefore:            message("An instance is already running. Use /new for a fresh session, or /close before resuming another session.", "已有实例正在运行. 使用 /new 新建会话, 或先 /close 再恢复其他会话."),
	AnotherBindingDeletionPendingTryAgainLater:                     message("Another binding deletion is pending. Try again later.", "另一个绑定删除操作正在等待处理. 请稍后重试."),
	Args:                                     message("Args", "参数"),
	AssistantOutputBudgetExceeded:            message("Assistant output exceeded the bridge resource budget before task completion. The task outcome is uncertain and will not be replayed automatically.", "助手输出在任务完成前超过 Bridge 资源预算. 任务结果不确定, 不会自动重放."),
	AssistantOutputBudgetExceededSessionKept: message("Assistant output exceeded the bridge resource budget before task completion. The task outcome is uncertain and will not be replayed automatically. The session was kept open.", "助手输出在任务完成前超过 Bridge 资源预算. 任务结果不确定, 不会自动重放. 会话保持打开."),
	AttachmentCouldNotPrepared:               message("Attachment could not be prepared: %s", "无法准备附件: %s"),
	AttachmentDeliveryFailedWillNotReplayedAutomatically:                      message("Attachment delivery failed. It will not be replayed automatically.", "附件发送失败. 不会自动重放."),
	AttachmentDeliveryUncertainWillNotReplayedAutomatically:                   message("Attachment delivery uncertain. It will not be replayed automatically.", "附件发送结果不确定. 不会自动重放."),
	AutoresearchAdmissionInterruptedTaskOutcomeUncertainWillNotReplayed:       message("Autoresearch admission was interrupted. Its task outcome is uncertain and will not be replayed automatically.", "自动研究准入已中断. 任务结果不确定, 不会自动重放."),
	AutoresearchClearCompleted:                                                message("Autoresearch clear completed.", "自动研究清理已完成."),
	AutoresearchClearCouldNotConfirmedRuntimeClosedQueuedWork:                 message("Autoresearch clear could not be confirmed. The runtime is closed and queued work is paused; no clear will be replayed automatically.", "无法确认自动研究清理结果. 运行时已关闭, 排队任务已暂停; 不会自动重放清理操作."),
	AutoresearchClearRequiresIdleInstanceEmptyQueueStopResearch:               message("Autoresearch clear requires an idle instance and an empty queue. Stop research first.", "清理自动研究需要实例空闲且队列为空. 请先停止研究."),
	AutoresearchClearCanceledBecauseInstanceNoLongerIdleCommand:               message("Autoresearch clear was canceled because the instance is no longer idle or its command catalog changed.", "自动研究清理已取消, 因为实例不再空闲或命令目录已更改."),
	AutoresearchCommandCompletionCouldNotConfirmedWillNotReplayed:             message("Autoresearch command completion could not be confirmed. It will not be replayed automatically.", "无法确认自动研究命令是否完成. 不会自动重放该命令."),
	AutoresearchControlCompletionCouldNotConfirmedTaskOutcomeUncertain:        message("Autoresearch control completion could not be confirmed. Its task outcome is uncertain and will not be replayed automatically.", "无法确认自动研究控制操作是否完成. 任务结果不确定, 不会自动重放."),
	AutoresearchControlCanceledOutcomeUncertainNoControlWillReplayed:          message("Autoresearch control was canceled. Its outcome is uncertain; no control will be replayed automatically.", "自动研究控制操作已取消. 结果不确定; 不会自动重放控制操作."),
	AutoresearchControlInterruptedWillNotReplayedAutomatically:                message("Autoresearch control was interrupted. It will not be replayed automatically.", "自动研究控制操作已中断. 不会自动重放."),
	AutoresearchControlsMustSentDirectlyClearAlsoRequiresConfirmation:         message("Autoresearch controls must be sent directly; clear also requires confirmation. No command was submitted.", "自动研究控制命令必须直接发送; 清理还需要确认. 未提交命令."),
	AutoresearchCouldNotConfirmedDisabledQueuedWorkPaused:                     message("Autoresearch could not be confirmed disabled. Queued work is paused: %s", "无法确认自动研究已禁用. 排队任务已暂停: %s"),
	AutoresearchCouldNotConfirmedDisabledRuntimeClosedQueuedWork:              message("Autoresearch could not be confirmed disabled. The runtime is closed and queued work is paused. Use /autoresearch off to retry or /close; nothing will be replayed automatically.", "无法确认自动研究已禁用. 运行时已关闭, 排队任务已暂停. 使用 /autoresearch off 重试或使用 /close; 不会自动重放任何操作."),
	AutoresearchEndedInterruptedFailedRoundWillNotReplayedAutomatically:       message("Autoresearch ended with an interrupted or failed round. It will not be replayed automatically.", "自动研究因某轮中断或失败而结束. 不会自动重放."),
	AutoresearchCheckTimedOut:                                                 message("Autoresearch status check timed out twice. This does not mean it is enabled. Input cancelled before submission. Use /autoresearch off to disable it and resume the queue, then resend this input, or /close.", "自动研究状态检查两次超时, 不代表已开启. 本条输入已取消, 未提交. 可用 /autoresearch off 关闭自动研究并恢复队列, 再重发本条输入, 或用 /close 关闭会话."),
	AutoresearchModeCouldNotConfirmedNoWaitingInputSubmitted:                  message("Autoresearch mode could not be confirmed. This does not mean it is enabled. Input cancelled before submission. Use /autoresearch off to disable it and resume the queue, then resend this input, or /close.", "无法确认自动研究状态, 不代表已开启. 本条输入已取消, 未提交. 可用 /autoresearch off 关闭自动研究并恢复队列, 再重发本条输入, 或用 /close 关闭会话."),
	AutoresearchModeCouldNotConfirmedCurrentOrdinaryTaskLeft:                  message("Autoresearch mode could not be confirmed. The current ordinary task was left running; queued work is paused. Use /autoresearch off to retry or /close.", "无法确认自动研究模式. 当前普通任务继续运行; 排队任务已暂停. 使用 /autoresearch off 重试或使用 /close."),
	AutoresearchModeCouldNotConfirmedOldTaskInterruptedWill:                   message("Autoresearch mode could not be confirmed. The old task was interrupted and will not be replayed automatically.", "无法确认自动研究模式. 旧任务已中断, 不会自动重放."),
	AutoresearchModeDisabledOldResearchTaskNotReplayed:                        message("Autoresearch mode disabled. The old research task was not replayed.", "自动研究模式已禁用. 未重放旧研究任务."),
	AutoresearchModeAlreadyDisabledCurrentOrdinaryTaskLeftRunning:             message("Autoresearch mode is already disabled. The current ordinary task was left running.", "自动研究模式已处于禁用状态. 当前普通任务继续运行."),
	AutoresearchOutputExceededBridgeResourceBudgetOutcomeUncertainWill:        message("Autoresearch output exceeded the bridge resource budget. Its outcome is uncertain and it will not be replayed automatically.", "自动研究输出超过 Bridge 资源预算. 结果不确定, 不会自动重放."),
	AutoresearchSettlementCouldNotConfirmedTaskOutcomeUncertainWill:           message("Autoresearch settlement could not be confirmed. The task outcome is uncertain and will not be replayed automatically.", "无法确认自动研究是否已结束. 任务结果不确定, 不会自动重放."),
	AutoresearchForciblyInterruptedTaskOutcomeUncertainWillNotReplayed:        message("Autoresearch was forcibly interrupted. Its task outcome is uncertain and will not be replayed automatically.", "自动研究已被强制中断. 任务结果不确定, 不会自动重放."),
	AutoresearchInterruptedFailedOutcomeUncertainWillNotReplayedAutomatically: message("Autoresearch was interrupted or failed. Its outcome is uncertain and it will not be replayed automatically.", "自动研究已中断或失败. 结果不确定, 不会自动重放."),
	Autoresearch:                                                 message("Autoresearch: %s", "自动研究: %s"),
	BindingChanged:                                               message("Binding changed", "绑定已更改"),
	BindingChangedBusyUseBindingsRefresh:                         message("Binding changed or busy. Use /bindings to refresh.", "绑定已更改或忙碌中. 请使用 /bindings 刷新."),
	BindingChangedUseBindingsRefresh:                             message("Binding changed. Use /bindings to refresh.", "绑定已更改. 使用 /bindings 刷新."),
	BindingDeletionUnavailableTryAgainLater:                      message("Binding deletion is unavailable. Try again later.", "暂时无法删除绑定. 请稍后重试."),
	BindingBusyTryAgainLater:                                     message("Binding is busy. Try again later.", "绑定忙碌中. 请稍后重试."),
	BindingBusyTryAgainWhenTaskQueueIdle:                         message("Binding is busy. Try again when its task and queue are idle.", "绑定忙碌中. 请在任务和队列空闲时重试."),
	BotAPIUnavailable:                                            message("Bot API unavailable", "Bot API 不可用"),
	Cancel:                                                       message("Cancel", "取消"),
	CancelledWithDetail:                                          message("Cancel\n%s", "取消\n%s"),
	Canceled:                                                     message("Canceled", "已取消"),
	CancelledQueuedTask:                                          message("Cancelled queued task.", "已取消排队任务."),
	CannotAccessNamedWorkspace:                                   message("Cannot access the named workspace.", "无法访问命名工作区."),
	CannotAccessProjectPath:                                      message("Cannot access the project path.", "无法访问项目路径."),
	CannotCreateMigrationOperationID:                             message("Cannot create a migration operation ID.", "无法创建迁移操作 ID."),
	CannotCreateBindingListMenu:                                  message("Cannot create the binding list menu.", "无法创建绑定列表菜单."),
	CannotCreateNativeSelectionMenuDialogCanceled:                message("Cannot create the native selection menu. The dialog was canceled.", "无法创建原生选择菜单. 对话框已取消."),
	CannotCreateQueueMenu:                                        message("Cannot create the queue menu.", "无法创建队列菜单."),
	CannotCreateSessionSelectionMenu:                             message("Cannot create the session selection menu.", "无法创建会话选择菜单."),
	CannotCreateWorkingDirectoryExistingInstanceStillRunning:     message("Cannot create the working directory. The existing instance is still running.", "无法创建工作目录. 现有实例仍在运行."),
	CannotDetermineAbsoluteUserHomeDirectory:                     message("Cannot determine an absolute user home directory.", "无法确定用户主目录的绝对路径."),
	CannotDetermineWorkingDirectoryUseNewNameProjectPath:         message("Cannot determine the working directory. Use /new <name or project path>.", "无法确定工作目录. 使用 /new <名称或项目路径>."),
	CannotExportInactiveSessionWhenOmpUsesCustomSession:          message("Cannot export an inactive session when omp uses a custom session directory.", "omp 使用自定义会话目录时, 无法导出未运行的会话."),
	CannotVerifyPickerExportInCustomSessionDir:                   message("The picker cannot verify this file when omp uses a custom session directory.", "omp 使用自定义会话目录时, 选择器无法验证此文件."),
	ExportCommittedBindingOnly:                                   message("Use this command only if you intend to export the bound file, not the picker entry:\n%s", "仅当你要导出绑定文件, 而不是选择器条目时, 使用此命令:\n%s"),
	CannotObtainOmpSessionIdentityWorkingDirectoryInstanceClosed: message("Cannot obtain omp session identity and working directory. The instance has been closed.", "无法获取 omp 会话标识和工作目录. 实例已关闭."),
	CannotQueryOmpThinkingConfigurationInstanceClosed:            message("Cannot query omp thinking configuration. The instance has been closed.", "无法查询 omp 思考配置. 实例已关闭."),
	CannotReadOMPSCycleRolesConfigurationUseModel:                message("Cannot read OMP's cycle roles for this configuration. Use /model provider/model.", "无法读取此配置的 OMP 循环角色. 请使用 /model provider/model."),
	CannotRegisterTelegramAttachmentDeliveryInstanceClosed:       message("Cannot register Telegram attachment delivery. The instance has been closed.", "无法注册 Telegram 附件发送功能. 实例已关闭."),
	CannotResolveProjectPath:                                     message("Cannot resolve the project path.", "无法解析项目路径."),
	CannotRestoreSourceSessionMigrationNotStarted:                message("Cannot restore the source session. Migration was not started.", "无法恢复源会话, 未开始迁移."),
	CheckingMigrationPrerequisites:                               message("Checking migration prerequisites.", "正在检查迁移前置条件."),
	ChooseCycleRoleModelProviderModel:                            message("Switch models", "切换模型"),
	ChooseThinkingLevelCurrentEffectiveLevelOMPMayAdjust:         message("Choose a thinking level\nCurrent effective level: %s\nOMP may adjust the requested level to match the model's capabilities.", "选择思考级别\n当前有效级别: %s\nOMP 可能根据模型能力调整请求的级别."),
	ChooseOMPCycleRoleCurrentModel:                               message("Choose an OMP cycle role\nCurrent model: %s", "选择 OMP 循环角色\n当前模型: %s"),
	ChooseOption:                                                 message("Choose an option", "请选择一个选项"),
	ToggleNativeFastMode:                                         message("Toggle fast mode", "切换快速模式"),
	ChoosePinOmpSessionWorkingDirectory:                          message("Resume or pin an OMP session", "恢复或置顶 OMP 会话"),
	ChooseThinkingLevelSession:                                   message("Set thinking level", "设置思考级别"),
	ClearAutoresearch:                                            message("Clear autoresearch", "清理自动研究"),
	ClearAutoresearchNativeClearCanHardResetTrackedFiles:         message("Clear autoresearch? Native clear can hard-reset tracked files and delete untracked files, unless --keep-tree is supplied. This cannot be undone by the bridge.", "清理自动研究? 除非指定 --keep-tree, 原生清理可能硬重置已跟踪文件并删除未跟踪文件. 桥接器无法撤销此操作."),
	Close:                        message("Close", "关闭"),
	CloseChooseBindingDeletion:   message("Close and delete idle binding for %s?\nActive tasks and pending work cannot be deleted.\nBinding: remove the selected conversation's binding, previous binding snapshots, and all its Pins; keep native session files.\nBinding+Session: permanently delete the associated OMP session and artifacts. It also removes bindings and history for the verified file, including in other topics.\nClosed/Released bindings with the same recorded path do not block deletion. A same-ID binding with a different or unknown path blocks deletion, as does an in-use OMP runtime, active task, startup or migration.\nWorkspace files will NOT be deleted.", "关闭并删除 %s 的空闲绑定?\n无法删除活动任务及待处理工作.\nBinding: 移除所选对话的绑定、历次绑定快照和全部 Pin, 保留原生会话文件.\nBinding+Session: 永久删除关联的 OMP 会话及 artifacts. 同时清理已验证文件的绑定和历史, 包括其他话题中的引用.\n记录相同路径的 Closed/Released 绑定不阻止删除. 同 ID 的绑定记录不同或未知路径, 或 OMP Runtime 正在使用、有活跃任务、正在启动或迁移时, 均阻止删除.\n不会删除工作目录文件."),
	CloseOmpKeepWorkspaceSession: message("Close omp, keep workspace and session", "关闭 omp, 保留工作目录和会话"),
	Closed:                       message("Closed", "已关闭"),
	CommandsUnknownUnsupportedSourceNotSupportedBridgeNoCommand: message("Commands with an unknown or unsupported source are not supported by the bridge. No command was submitted.", "桥接器不支持来源未知或不受支持的命令. 未提交命令."),
	CompactContextWhileIdle:    message("Compact context while idle", "空闲时压缩上下文"),
	GoalCommand:                message("Manage goal", "管理目标"),
	GoalIdleRequired:           message("Start, resume, or remove a goal only in an idle session with an empty queue and autoresearch off. Use /stop to interrupt a running goal.", "仅在会话空闲、队列为空且 autoresearch 关闭时启动、恢复或移除目标. 要中断运行中的目标, 请用 /stop."),
	GoalUnavailable:            message("Could not read native goal state. Check that OMP supports the goal RPC and retry.", "无法读取原生目标状态. 请确认 OMP 支持 goal RPC 后重试."),
	GoalAlreadyPaused:          message("This session already has a paused goal. Use /goal resume to continue it, or /goal off to remove it before creating a new goal.", "当前会话已有暂停的目标. 使用 /goal resume 继续执行, 或先用 /goal off 移除旧目标, 再创建新目标."),
	GoalRejected:               message("This session already has an unfinished goal (status: %s). Check /goal status. While idle, use /goal set <objective> to replace an active goal or /goal off to remove it.", "当前会话已有未完成的目标 (状态: %s). 使用 /goal status 查看详情. 会话空闲时可用 /goal set <目标> 替换活动目标, 或用 /goal off 移除它."),
	GoalDisabled:               message("OMP did not start the goal. Enable goal.enabled in OMP settings.", "OMP 未启动目标. 请在 OMP 设置中开启 goal.enabled."),
	GoalPlanMode:               message("Exit plan mode with `/plan off` and retry.", "请使用 `/plan off` 退出计划模式后重试."),
	GoalNoTools:                message("OMP did not start the goal. Goal mode is unavailable in a --no-tools session.", "OMP 未启动目标. --no-tools 会话不支持目标模式."),
	GoalScopeChanged:           message("The native session changed before the goal command was sent. No goal command was submitted.", "发送目标命令前原生会话已切换. 未提交目标命令."),
	GoalOutcomeUncertain:       message("Goal outcome is uncertain. The OMP instance was closed; the command will not be replayed. Use /goal status to inspect the saved state.", "目标执行结果不确定. 已关闭 OMP 实例, 不会重放命令. 用 /goal status 检查已保存状态."),
	GoalNone:                   message("No native goal is visible in this OMP session.", "当前 OMP 会话没有可见的原生目标."),
	GoalStatus:                 message("OMP goal (%s):\n%s", "OMP 目标 (%s):\n%s"),
	GoalDropped:                message("OMP goal removed.", "已移除 OMP 目标."),
	GoalNotPaused:              message("There is no paused goal to resume. Check /goal status.", "没有可恢复的已暂停目标. 请检查 /goal status."),
	GoalNoRun:                  message("OMP accepted the goal command but did not start a turn. Check that goal.continuationModes includes rpc, and use /goal status to inspect the goal.", "OMP 接受了目标命令但未启动新一轮. 请检查 goal.continuationModes 是否包含 rpc, 并用 /goal status 查看目标."),
	GoalStoppedContinuing:      message("OMP stopped running this goal (status: %s). The goal has not been reported complete.", "OMP 已停止继续运行此目标 (状态: %s). 目标未报告完成."),
	CompactingContext:          message("Compacting context...", "正在压缩上下文..."),
	Compacting:                 message("Compacting...", "正在压缩..."),
	CompactionCompletedContext: message("Compaction completed.\nContext: %s", "压缩已完成.\n上下文: %s"),
	CompactionFailedOutcomeUncertainInstanceClosedWillResumeOn: message("Compaction failed or its outcome is uncertain. The instance was closed and will resume on the next request.", "压缩失败或结果不确定. 实例已关闭, 将在下次请求时恢复."),
	CompactionCanceledInstanceClosedWillResumeOnNextRequest:    message("Compaction was canceled. The instance was closed and will resume on the next request.", "压缩已取消. 实例已关闭, 将在下次请求时恢复."),
	Config:                                 message("Config", "配置"),
	Confirm:                                message("Confirm", "确认"),
	ConfirmationRequired:                   message("Confirmation required", "需要确认"),
	Confirmed:                              message("Confirmed", "已确认"),
	Connected:                              message("Connected", "已连接"),
	CouldNotCloseBindingsMenuTapCloseAgain: message("Could not close the bindings menu. Tap Close again.", "无法关闭绑定菜单. 请再次点击关闭."),
	CouldNotCloseQueueMenuTapCloseAgain:    message("Could not close the queue menu. Tap Close again.", "无法关闭队列菜单. 请再次点击关闭."),
	CurrentOMPArgumentPresetAsteriskMarksCurrentPresetChoose: message("Current OMP argument preset: %d\nAsterisk marks the current preset.\nChoose a preset:", "当前 OMP 参数预设: %d\n星号标记当前预设.\n请选择预设:"),
	Database:     message("Database", "数据库"),
	Delete:       message("Delete", "删除"),
	DeleteFailed: message("Delete failed", "删除失败"),
	DeleteOmpSessionTitleIDDeletesSavedOMPSession: message("Delete omp session?\n\nTitle: %s\nID: %s\n\nThis deletes the saved OMP session and its artifacts.\nThe workspace files will not be deleted.", "删除 omp 会话?\n\n标题: %s\nID: %s\n\n此操作将删除已保存的 OMP 会话及其产物.\n工作目录中的文件不会被删除."),
	DeleteUnavailable:                    message("Delete unavailable", "无法删除"),
	Deleted:                              message("Deleted", "已删除"),
	Deleting:                             message("Deleting", "正在删除"),
	DiagnosticsAlreadyRunning:            message("Diagnostics are already running.", "诊断已在运行."),
	DiagnosticsTimedOutRunDoctorAgain:    message("Diagnostics timed out. Run /doctor again.", "诊断超时. 请重新运行 /doctor."),
	DiagnosticsUnavailableRunDoctorAgain: message("Diagnostics unavailable. Run /doctor again.", "诊断不可用. 请重新运行 /doctor."),
	Disk:                                 message("Disk", "磁盘"),
	Export:                               message("Export", "导出"),
	ExportOmpSessionExportHtmlSessionId:  message("Export an OMP session", "导出 OMP 会话"),
	ExportOmpSession:                     message("Export omp session", "导出 omp 会话"),
	ExtensionCommandsNotSupportedBridgeBecauseTheyCanChange: message("Extension commands are not supported by the bridge because they can change the native session without updating its binding. No command was submitted.", "桥接器不支持扩展命令, 因为它们可能更改原生会话却不更新绑定. 未提交命令."),
	FAIL:                                    message("FAIL", "失败"),
	FailedCheckSessionStateNoSessionDeleted: message("Failed to check the session state. No session was deleted.", "检查会话状态失败. 未删除任何会话."),
	FailedCloseSavedBinding:                 message("Failed to close the saved binding.", "关闭已保存绑定失败."),
	FailedCreateWorkingDirectory:            message("Failed to create the working directory.", "无法创建工作目录."),
	FailedDeleteOmpSessionUseResumeCheckStatusBefore:        message("Failed to delete the omp session. Use /resume to check its status before trying again.", "删除 omp 会话失败. 请使用 /resume 检查状态后再重试."),
	FailedDeleteSavedBinding:                                message("Failed to delete the saved binding.", "删除已保存绑定失败."),
	FailedDisplaySavedBindingsUseBindingsTryAgain:           message("Failed to display saved bindings. Use /bindings to try again.", "显示已保存绑定失败. 请使用 /bindings 重试."),
	FailedDisplayNativeSelectionMenuDialogCanceled:          message("Failed to display the native selection menu. The dialog was canceled.", "无法显示原生选择菜单. 对话框已取消."),
	FailedDisplayQueueUseQueueTryAgain:                      message("Failed to display the queue. Use /queue to try again.", "显示队列失败. 请使用 /queue 重试."),
	FailedDisplaySessionSelectionMenuUseTryAgain:            message("Failed to display the session selection menu. Use %s to try again.", "显示会话选择菜单失败. 请使用 %s 重试."),
	FailedReadModelSettings:                                 message("Failed to read model settings.", "读取模型设置失败."),
	FailedReadPinnedSessions:                                message("Failed to read pinned sessions.", "读取置顶会话失败."),
	FailedReadSavedBindings:                                 message("Failed to read saved bindings.", "读取已保存绑定失败."),
	FailedReadSessionBinding:                                message("Failed to read the session binding.", "无法读取会话绑定."),
	FailedReadSessionState:                                  message("Failed to read the session state.", "无法读取会话状态."),
	FailedReadSession:                                       message("Failed to read the session.", "无法读取会话."),
	FailedResumeOmpStartupOutcomeUncertainUseCloseBefore:    message("Failed to resume omp. The startup outcome is uncertain; use /close before retrying.", "无法恢复 omp. 启动结果不确定; 请先使用 /close 再重试."),
	FailedResumeReleasedOMPSessionNoPromptSubmitted:         message("Failed to resume the released OMP session. No prompt was submitted.", "无法恢复已释放的 OMP 会话. 未提交提示词."),
	FailedSaveOMPArgumentPresetSelection:                    message("Failed to save the OMP argument preset selection.", "无法保存 OMP 参数预设选择."),
	FailedSaveSessionBindingInstanceClosed:                  message("Failed to save the session binding. The instance has been closed.", "无法保存会话绑定. 实例已关闭."),
	FailedSaveStartupIntent:                                 message("Failed to save the startup intent: %s", "无法保存启动意图: %s"),
	FailedSendConfirmationOperationCanceled:                 message("Failed to send the confirmation. The operation was canceled.", "无法发送确认消息. 操作已取消."),
	FailedStartOmpStartupOutcomeUncertainUseCloseBefore:     message("Failed to start omp. The startup outcome is uncertain; use /close before retrying.", "无法启动 omp. 启动结果不确定; 请先使用 /close 再重试."),
	StartupTimeoutPendingConfirm:                            message("OMP startup timed out; an unanswered Extension confirmation request was detected. This Bridge does not support startup interactions.\nMake the Extension start without interaction, or move confirmation to a user command after startup.", "OMP 启动超时, 检测到未应答的 Extension 确认请求. 当前 Bridge 不支持启动阶段交互.\n请让 Extension 无需交互即可启动, 或将确认移至启动后的用户命令."),
	StartupTimeoutPendingUI:                                 message("OMP startup timed out; an unanswered Extension interaction request was detected. This Bridge does not support startup interactions.\nMake the Extension start without interaction, or move interaction to a user command after startup.", "OMP 启动超时, 检测到未应答的 Extension 交互请求. 当前 Bridge 不支持启动阶段交互.\n请让 Extension 无需交互即可启动, 或将交互移至启动后的用户命令."),
	StartupOutcomeUnconfirmedUseClose:                       message("The startup outcome is unconfirmed; use /close before retrying.", "启动结果未确认, 请先使用 /close 再重试."),
	FailedUpdatePinnedSessions:                              message("Failed to update pinned sessions.", "更新置顶会话失败."),
	ChooseBindingDeletion:                                   message("Delete saved binding for %s?\nBinding: remove the selected conversation's binding, previous binding snapshots, and all its Pins; keep native session files.\nBinding+Session: permanently delete the associated OMP session and artifacts. It also removes bindings and history for the verified file, including in other topics.\nClosed/Released bindings with the same recorded path do not block deletion. A same-ID binding with a different or unknown path blocks deletion, as does an in-use OMP runtime, active task, startup or migration.\nWorkspace files will NOT be deleted.", "删除 %s 的已保存绑定?\nBinding: 移除所选对话的绑定、历次绑定快照和全部 Pin, 保留原生会话文件.\nBinding+Session: 永久删除关联的 OMP 会话及 artifacts. 同时清理已验证文件的绑定和历史, 包括其他话题中的引用.\n记录相同路径的 Closed/Released 绑定不阻止删除. 同 ID 的绑定记录不同或未知路径, 或 OMP Runtime 正在使用、有活跃任务、正在启动或迁移时, 均阻止删除.\n不会删除工作目录文件."),
	FormatLine:                                              message("Format: %s", "格式: %s"),
	HandoffCanceledWithoutResultInstanceClosedWillResumeOn:  message("Handoff canceled without a result. The instance was closed and will resume on the next request.", "交接已取消且没有结果. 实例已关闭, 将在下次请求时恢复."),
	HandoffCompleted:                                        message("Handoff completed.", "交接已完成."),
	HandoffFailedOutcomeUncertainInstanceClosedWillResumeOn: message("Handoff failed or its outcome is uncertain. The instance was closed and will resume on the next request.", "交接失败或结果不确定. 实例已关闭, 将在下次请求时恢复."),
	HandoffRequested:                                        message("Handoff requested.", "已请求交接."),
	HandoffResultCouldNotConfirmedInstanceClosedWillResume:  message("Handoff result could not be confirmed. The instance was closed and will resume on the next request.", "无法确认交接结果. 实例已关闭, 将在下次请求时恢复."),
	Inbox:                   message("Inbox", "收件箱"),
	InvalidWorkingDirectory: message("Invalid working directory.", "工作目录无效."),
	InvalidWorkingDirectoryExistingInstanceStillRunning:               message("Invalid working directory. The existing instance is still running.", "工作目录无效. 现有实例仍在运行."),
	ListSavedBindingsBindingsOld:                                      message("List saved bindings", "列出已保存的绑定"),
	MainChat:                                                          message("Main chat", "主聊天"),
	MigrateContextMigrateRecoverOldSessionIdSessionFile:               message("Migrate context (absolute file path)", "迁移上下文 (文件须用绝对路径)"),
	MigrationCompleteWorkspaceSessionOldSessionPreservedCanRestored:   message("Migration complete.\nWorkspace: %s\nSession: %s\nThe old session was preserved and can be restored with /resume.", "迁移完成.\n工作目录: %s\n会话: %s\n旧会话已保留, 可通过 /resume 恢复."),
	MigrationExplicitlyRecoveredWorkspaceSession:                      message("Migration explicitly recovered.\nWorkspace: %s\nSession: %s", "迁移已显式恢复.\n工作目录: %s\n会话: %s"),
	MigrationOnlyAllowedWhenTasksQueueSessionControlsAll:              message("Migration is only allowed when tasks, the queue, and session controls are all idle.", "仅允许在任务, 队列及会话控制全部空闲时迁移."),
	MigrationUnresolvedInputNeitherQueuedNorSubmittedUseStatus:        message("Migration is unresolved. This input was neither queued nor submitted. Use /status for explicit recovery options.", "迁移尚未解决, 本条输入未排队也未提交. 使用 /status 查看显式恢复方式."),
	MigrationStartedHandoffMayTakeUpSBindingWill:                      message("Migration started. Handoff may take up to 180s. The binding will not switch until verification completes.", "开始迁移. Handoff 最多等待 180s, 完成验证前不会切换绑定."),
	MigrationUnresolved:                                               message("Migration unresolved", "迁移尚未解决"),
	MigrationUnresolvedOperationPhaseSourceSession:                    message("Migration unresolved.\nOperation: %s\nPhase: %s\nSource session: %s", "迁移尚未解决.\n操作: %s\n阶段: %s\n源会话: %s"),
	MigrationNotConfirmedRuntimeStoppedBindingMigrationLockPreserved:  message("Migration was not confirmed. The runtime was stopped; the binding and migration lock were preserved. No automatic retry will occur.\n", "迁移未确认, Runtime 已停止, 绑定和迁移锁已保留. 不会自动重试.\n"),
	MigrationNotStartedCheckOmpTelegramMigrateV1Extension:             message("Migration was not started. Check that the omp_telegram_migrate_v1 extension is explicitly loaded through omp.args, and that the source session can be restored and is fully idle.", "未开始迁移. 请确认已通过 omp.args 显式加载 omp_telegram_migrate_v1 Extension, 且源会话可恢复并已完全空闲."),
	MoveCurrentSessionWorkspace:                                       message("Move session workspace (absolute path)", "迁移会话工作目录 (绝对路径)"),
	WorkspaceMoveCompleted:                                            message("Topic workspace updated to %s. Session: %s", "话题工作目录已更新为 %s. Session: %s"),
	WorkspaceMoveSharedSession:                                        message("This OMP session is bound to another topic. Move is blocked to avoid leaving that topic with a stale session path.", "此 OMP session 还绑定到其他话题. 为避免其他话题保留过期路径, 已拒绝迁移."),
	WorkspaceMoveUnconfirmed:                                          message("The OMP move could not be confirmed. It will not be retried automatically. Use /resume <session ID> to recover the current native session state.", "无法确认 OMP 迁移结果. 不会自动重试. 使用 /resume <session ID> 恢复当前原生 session 状态."),
	WorkspaceMoveRejected:                                             message("OMP rejected the workspace move. Check the native command output.", "OMP 拒绝了工作目录迁移. 请检查原生命令输出."),
	WorkspaceMoveNoChange:                                             message("OMP kept the session in %s. No topic binding change was made.", "OMP 保持 session 位于 %s. 话题 binding 未更改."),
	WorkspaceMoveRequiresIdleTopic:                                    message("Workspace move requires an idle topic, an empty queue, and no active session controls.", "工作目录迁移要求当前话题空闲, 队列为空且没有正在进行的会话控制."),
	WorkspaceMoveAlreadySubmittedCannotStop:                           message("The OMP move has already been submitted and cannot be stopped safely. Wait for confirmation; an uncertain result will not be retried automatically.", "OMP 迁移已提交, 无法安全中止. 请等待结果确认; 若结果不确定, 不会自动重试."),
	ModelRoleNotSaved:                                                 message("Could not save the model role marker. It may be incorrect after restart.", "模型角色标记保存失败, 重启后标记可能不准确."),
	ModelSwitched:                                                     message("Model switched to %s.", "模型已切换为 %s."),
	NameOmpSessionNameTitle:                                           message("Name the OMP session", "命名 OMP 会话"),
	RenameTelegramTopicTitle:                                          message("Rename the Telegram topic", "重命名 Telegram 话题"),
	TopicTitleRequiresTopic:                                           message("Use /title inside a Telegram topic. Ordinary chats have no topic title to change.", "请在 Telegram 话题内使用 /title. 普通对话没有可修改的话题标题."),
	TopicTitleRenamePending:                                           message("A topic rename is still pending. Wait for it to finish before using /title again.", "话题改名仍在处理中. 请等待完成后再使用 /title."),
	TopicTitleRenameAccepted:                                          message("Telegram accepted the topic rename. Client display may be delayed or stale; synchronization is not guaranteed.", "Telegram 已接受话题改名. 客户端显示可能延迟或过时, 不保证同步."),
	TopicTitleRenameFailed:                                            message("Could not rename the Telegram topic. Check the title (1-128 characters), topic support, and the bot's topic-management permissions.", "无法重命名 Telegram 话题. 请检查标题 (1-128 个字符), 话题支持及 bot 的话题管理权限."),
	TopicTitleRenameUnconfirmed:                                       message("Telegram's topic rename result could not be confirmed. The title may have changed; client display may be stale.", "无法确认 Telegram 话题改名结果. 标题可能已修改, 客户端显示可能过时."),
	NativeCommandCompletionCouldNotConfirmedTaskOutcomeUncertain:      message("Native command completion could not be confirmed. The task outcome is uncertain and will not be replayed automatically.", "无法确认原生命令完成. 任务结果不确定, 不会自动重放."),
	NativeCommandDiscoveryUnavailableWaitingSlashCommandsNotSubmitted: message("Native command discovery is unavailable. Waiting slash commands were not submitted; the running task and runtime were preserved. Use /queue and Cancel on the waiting slash item to let later tasks continue.", "原生命令发现不可用. 未提交等待中的斜杠命令; 当前任务和运行时保持不变. 使用 /queue 并取消等待中的斜杠命令, 让后续任务继续."),
	NativeCommandFailedBeforeProducingConfirmedResultTaskOutcome:      message("Native command failed before producing a confirmed result. The task outcome is uncertain and will not be replayed automatically.", "原生命令在产生确认结果前失败. 任务结果不确定, 不会自动重放."),
	NativeControlUnavailable:                                          message("The native control command is unavailable in this session. No command was submitted.", "此会话的原生控制命令不可用. 未提交命令."),
	NativeControlUnconfirmed:                                          message("The native control result could not be confirmed and will not be replayed automatically. Before retrying, use /status to check whether fast is enabled; use /session info when idle to distinguish Fast from Ultrafast.", "无法确认原生控制结果, 不会自动重放. 重试前可用 /status 查看 fast 是否启用; 空闲时用 /session info 区分 Fast 和 Ultrafast."),
	NativeDiagnosticNotificationOmitted:                               message("Native diagnostic notification omitted.", "已省略原生诊断通知."),
	NativeOmpSessionListingFailed:                                     message("Native omp session listing failed: %s", "原生 omp 会话列表读取失败: %s"),
	NewSessionNewNameProjectPath:                                      message("Start a new session", "新建会话"),
	Next:                                                              message("Next", "下一页"),
	NoActiveTaskQueuedPromptsCleared:                                  message("No active task. Queued prompts cleared.", "没有活动任务. 已清空排队提示词."),
	NoCycleRolesConfiguredOMPUseModelProviderModel:                    message("No cycle roles are configured in OMP. Use /model provider/model.", "OMP 未配置循环角色. 请使用 /model provider/model."),
	NoInstanceRunningConversationStartNewNameProjectPath:              message("No instance is running in this conversation. Start with /new <name or project path>, or use /resume for a saved session.", "当前对话没有运行中的实例. 使用 /new <名称或项目路径> 创建, 或用 /resume 恢复已保存的会话."),
	NoInstanceRunningGlobalUncertainRecordsUseResumeRestore:           message("No instance is running. Global uncertain records: %d. Use /resume to restore a session; tasks are not replayed automatically.", "没有运行中的实例. 全局不确定记录: %d. 使用 /resume 恢复会话; 任务不会自动重放."),
	NoSavedConversationBindings:                                       message("No saved conversation bindings.", "没有已保存的会话绑定."),
	NoWorkingDirectorySelectedUseNewNamePathResume:                    message("No working directory is selected. Use /new <name or path>, or /resume first.", "尚未选择工作目录. 请先使用 /new <名称或路径> 或 /resume."),
	OK:                                     message("OK", "正常"),
	OMPArgumentPresetChangedUseResumeAgain: message("OMP argument preset changed. Use /resume again.", "OMP 参数预设已更改. 请重新使用 /resume."),
	OMPBinary:                              message("OMP binary", "OMP 程序"),
	OMPDidNotReportThinkingLevelSession:    message("OMP did not report a thinking level for this session.", "OMP 未报告此会话的思考级别."),
	OMPDidNotReportResultingThinkingLevelChangeCould:  message("OMP did not report the resulting thinking level. The change could not be confirmed.", "OMP 未报告修改后的思考级别. 无法确认修改结果."),
	OMPDoesNotSupportNativeCommandDiscoverySlashInput: message("OMP does not support native command discovery. Slash input was cancelled because its command source cannot be verified. Use an OMP version with command discovery, or send ordinary text without a leading slash.", "OMP 不支持原生命令发现. 无法验证命令来源, 已取消斜杠输入. 请使用支持命令发现的 OMP 版本, 或发送不以斜杠开头的普通文本."),
	OMPAlreadyStarting:            message("OMP is already starting.", "OMP 已在启动中."),
	OMPStarting:                   message("OMP is starting", "OMP 正在启动"),
	OMPStartingTryAgainAfterReady: message("OMP is starting. Try again after it is ready.", "OMP 正在启动. 请在就绪后重试."),
	OMPNativeCommand:              message("OMP native command", "OMP 原生命令"),
	OnlyBindingAnotherConversationWithoutPendingStartCanDeleted: message("Only a binding in another conversation without a pending start can be deleted.", "只能删除其他会话中没有待启动操作的绑定."),
	Open:                message("Open", "已打开"),
	Outbox:              message("Outbox", "发件箱"),
	PageChanged:         message("Page changed.", "已切换页面."),
	Pin:                 message("Pin", "置顶"),
	PreparingAttachment: message("Preparing attachment...", "正在准备附件..."),
	Preset:              message("Preset %d", "预设 %d"),
	Previous:            message("Previous", "上一页"),
	Processing:          message("⚙️", "⚙️"),
	Assistant:           message("💬", "💬"),
	PromptExceedsOmpRPCFrameLimitNoTaskSubmitted: message("Prompt exceeds the omp RPC frame limit. No task was submitted.", "提示词超过 omp RPC 帧大小限制. 未提交任务."),
	PromptNotSubmittedSessionStayedBusy:          message("Prompt was not submitted because the session stayed busy. Send it again when the session is idle.", "会话持续繁忙, 未提交提示词. 会话空闲后请重新发送."),
	ProvideOldFullSessionIDAbsolutePathNewJSONL:  message("Provide old, a full session ID, or the absolute path to the new JSONL file.", "请提供 old, 完整会话 ID, 或新 JSONL 的绝对路径."),
	QueueRunningPending:                          message("Queue\nRunning: %s\nPending: %d", "队列\n运行中: %s\n待处理: %d"),
	QueuePromptAfterCurrentTask:                  message("Queue a follow-up", "追加排队任务"),
	QueuedAlbum:                                  message("Queued album", "排队中的相册"),
	QueuedAttachment:                             message("Queued attachment", "排队中的附件"),
	QueuedTask:                                   message("Queued task", "排队中的任务"),
	Received:                                     message("Received", "已收到"),
	RecentTools:                                  message("**Recent tools:**", "**最近的工具:**"),
	Released:                                     message("Released", "已释放"),
	ReplyTruncated:                               message("Reply truncated because it exceeded the Telegram display budget.", "回复超过 Telegram 显示预算, 已截断."),
	Result:                                       message("Result", "结果"),
	RetryingAutomatically:                        message("Retrying automatically...", "正在自动重试..."),
	RunNativeHandoffHandoffInstructions:          message("Run native handoff", "执行原生 handoff"),
	RunOmpReviewReviewArguments:                  message("Run OMP review", "执行 OMP 审查"),
	RunSafeDiagnostics:                           message("Run safe diagnostics", "运行安全诊断"),
	BtwCommand:                                   message("Ask a side question or browse its history", "独立提问或查看侧问历史"),
	HelpBtw:                                      message("Use `/btw <question>` without interrupting the main task. Reply to a BTW answer with `/btw <question>` to continue. `/btw` opens this session's history. `/btw cancel` stops only the side question. A steering suggestion is sent only when you confirm it.", "用 `/btw <问题>` 独立提问, 不打断主任务. 回复 BTW 答案并发送 `/btw <问题>` 可继续追问. `/btw` 查看当前会话的侧问历史, `/btw cancel` 只取消侧问. 只有确认后才会把建议发送给主任务."),
	BtwBusy:                                      message("A BTW request is already running. Wait or use `/btw cancel`.", "已有 BTW 请求进行中. 请等待或用 `/btw cancel` 取消侧问."),
	BtwRunning:                                   message("Answering side question...", "正在回答侧问..."),
	BtwCancel:                                    message("Cancel BTW", "取消侧问"),
	BtwCancelUnconfirmed:                         message("BTW cancellation was not confirmed. Check /btw history.", "无法确认侧问已取消. 请用 /btw 查看历史."),
	BtwCancelled:                                 message("BTW cancelled.", "BTW 侧问已取消."),
	BtwInterrupted:                               message("BTW interrupted.", "BTW 侧问已中断."),
	BtwUnavailable:                               message("OMP could not accept the BTW request. Check the current session and OMP version.", "OMP 无法受理 BTW 请求. 请检查当前会话和 OMP 版本."),
	BtwFailed:                                    message("BTW failed. The main task is unaffected.", "BTW 侧问失败, 不影响主任务."),
	BtwUncertain:                                 message("BTW outcome unknown. Check `/btw` history. The question will not be replayed.", "BTW 结果不确定, 请用 `/btw` 查看历史. 不会自动重发问题."),
	BtwExpired:                                   message("This BTW reference has expired. Reopen it with /btw.", "此 BTW 引用已失效. 请用 /btw 重新打开."),
	BtwNotRunning:                                message("No cancellable BTW question of yours is running.", "当前没有你可以取消的 BTW 侧问."),
	BtwHistory:                                   message("BTW history", "BTW 侧问历史"),
	BtwEmpty:                                     message("No BTW history in this session.", "当前会话没有 BTW 历史."),
	BtwContinue:                                  message("Reply with `/btw <question>` to continue.", "回复此消息并发送 `/btw <问题>` 可继续追问."),
	BtwSuggestion:                                message("Suggested guidance", "给主任务的建议"),
	BtwSteer:                                     message("Send to main task", "发送给主任务"),
	BtwClose:                                     message("Close", "关闭"),
	BtwRetrySteer:                                message("Cannot steer right now. Try again when the main task is ready.", "主任务暂时无法接收建议, 请稍后重试."),
	BtwAccepted:                                  message("Submitting guidance to the main task.", "正在向主任务提交建议."),
	BtwSaveFailed:                                message("OMP could not save BTW history. The answer may not be available after a restart.", "OMP 无法保存 BTW 历史, 重启后可能无法查看答案."),
	CheckBridgeVersion:                           message("Check for omp-telegram updates", "检查 omp-telegram 更新"),
	HelpUpdate:                                   message("Compare the running bridge with the latest stable release on GitHub. This command never installs updates or restarts the service. To upgrade, run `omp-telegram update` on the host.", "对比当前运行的 Bridge 与 GitHub 最新稳定版. 此命令不会安装更新或重启服务. 如需升级, 请在主机上运行 `omp-telegram update`."),
	UpdateCheckPending:                           message("An update check is already running.", "正在检查更新, 请稍候."),
	UpdateCheckFailed:                            message("omp-telegram: %s\nCould not check the latest release on GitHub. Try /update again later.", "omp-telegram: %s\n无法查询 GitHub 最新稳定版. 请稍后重试 /update."),
	UpdateVersions:                               message("omp-telegram\nCurrent: %s\nLatest stable: %s", "omp-telegram\n当前版本: %s\n最新稳定版: %s"),
	UpdateAvailable:                              message("Update available. Run `omp-telegram update` on the host to upgrade.", "有新版本可用. 请在主机上运行 `omp-telegram update` 升级."),
	UpdateCurrent:                                message("You are running the latest stable version.", "当前已是最新稳定版."),
	UpdateAhead:                                  message("The running version is newer than the latest stable release.", "当前版本高于最新稳定版."),
	UpdateDevelopment:                            message("Development build. Version comparison is unavailable.", "当前为开发构建, 无法比较版本先后."),
	Running:                                      message("Running", "运行中"),
	ThinkingPhase:                                message("Thinking...", "正在思考..."),
	ThinkingSummary:                              message("**Thinking summary:**", "**思考摘要:**"),
	ToolRunningPhase:                             message("Running tool...", "正在运行工具..."),
	RunningTools:                                 message("Running tools...", "正在运行多个工具..."),
	Runtime:                                      message("Runtime", "运行时"),
	SQLiteCheckUnavailable:                       message("SQLite check unavailable", "SQLite 检查不可用"),
	SQLiteQuickCheckFailed:                       message("SQLite quick check failed", "SQLite 快速检查失败"),
	SavedBindingDeletedWorkspaceNativeOMPSessionHistoryPreserved: message("Saved binding deleted. Workspace and native OMP session history were preserved.", "已删除保存的绑定. 工作目录和原生 OMP 会话历史已保留."),
	BindingOnly:                            message("Binding", "Binding"),
	BindingAndSession:                      message("Binding+Session", "Binding+Session"),
	SavedBindingAndSessionDeleted:          message("Saved binding and native OMP session deleted. Workspace files were preserved.", "已删除保存的绑定及原生 OMP 会话. 工作目录文件已保留."),
	BindingSessionDeleteFailed:             message("Native session deletion or temporary directory cleanup failed or was not confirmed. The saved binding was retained and may now be Closed; the session may already have been deleted. No automatic retry was made.", "原生会话删除或临时目录清理失败, 或结果未确认. 已保留绑定, 它可能已变为 Closed; 会话可能已经被删除. 未自动重试."),
	BindingSessionDeletePathConflict:       message("Another binding with the same Session ID records a different or unknown file path. No session was deleted. Binding would remove the selected conversation's binding, previous binding snapshots, and all its Pins, while keeping native session files.", "同一 Session ID 的其他绑定记录了不同或未知的文件路径. 未删除任何 Session. Binding 会移除所选对话的绑定、历次绑定快照和全部 Pin, 保留原生会话文件."),
	BindingSessionMissingReferencesCleared: message("The native Session file does not exist. Related bindings and history references were cleared. Workspace files were preserved.", "原生 Session 文件不存在. 已清理相关绑定和历史引用, 工作目录文件已保留."),
	BindingSessionMissingPathConflict:      message("The selected Session file does not exist, but another binding for the same Session ID records a different or unknown file path. No references were cleared. Workspace files were preserved.", "选中的 Session 文件不存在, 但同一 Session ID 的其他绑定记录了不同或未知的文件路径. 未清理任何引用, 工作目录文件已保留."),
	BindingSessionMissingUnconfirmed:       message("The Session file is present again, or its absence could not be verified. No references were cleared. No native deletion was attempted.", "Session 文件已重新出现, 或无法确认它仍不存在. 未清理任何引用, 未执行原生删除."),
	BindingSessionMissingCleanupFailed:     message("The native Session file does not exist, but its references could not be cleared. No native deletion was attempted.", "原生 Session 文件不存在, 但相关引用清理失败. 未执行原生删除."),
	BindingSessionIdentityUnavailable:      message("The binding does not identify a deletable native session. Binding would remove the selected conversation's binding, previous binding snapshots, and all its Pins, while keeping native session files.", "绑定未提供可删除的原生会话身份. Binding 会移除所选对话的绑定、历次绑定快照和全部 Pin, 保留原生会话文件."),
	BindingSessionFilePath:                 message("Session file: %s", "会话文件: %s"),
	SavedBindingsPage:                      message("Saved bindings\nPage %d/%d", "已保存的绑定\n第 %d/%d 页"),
	SavedBindingsOldestFirstPage:           message("Saved bindings (oldest first)\nPage %d/%d", "已保存的绑定 (最早使用优先)\n第 %d/%d 页"),
	SavedOmpSessions:                       message("Saved omp sessions", "已保存的 omp 会话"),
	SelectOMPArgumentPresetArgsNumber:      message("Choose launch preset", "选择启动预设"),
	ArgumentPresetSelected:                 message("Selected OMP argument preset %d.", "已选择 OMP 参数预设 %d."),
	NamedArgumentPresetSelected:            message("Selected OMP argument preset %d: %s.", "已选择 OMP 参数预设 %d: %s."),
	ArgumentPresetApplied:                  message("Applied OMP argument preset %d to this session. Other running conversations were not changed.", "已将 OMP 参数预设 %d 应用于当前 Session. 其他对话中运行的进程保持不变."),
	ArgumentPresetApplyFailed:              message("OMP argument preset %d was saved, but could not be applied to this session. The saved binding was retained; no task was replayed.", "已保存 OMP 参数预设 %d, 但未能应用于当前 Session. 已保留原绑定, 未重放任务."),
	ArgumentPresetIdleCheckFailed:          message("Cannot confirm that OMP is fully idle. The argument preset was not changed and the instance was not stopped.", "无法确认 OMP 已完全空闲. 参数预设未更改, 实例未停止."),
	ArgumentPresetSessionNotDurable:        message("The current session cannot be safely restored from disk. The argument preset was not changed and the instance was not stopped.", "当前 Session 无法从磁盘安全恢复. 参数预设未更改, 实例未停止."),
	Selected:                               message("Selected: %s", "已选择: %s"),
	SelectedID:                             message("Selected: %s\nID: %s", "已选择: %s\nID: %s"),
	SendAutoresearchDirectlyUsingCurrentNativeExtensionCommandNot: message("Send /autoresearch directly using the current native extension command, not through a followup or attachment. No command was submitted.", "请直接使用当前原生扩展命令发送 /autoresearch, 不要通过后续消息或附件发送. 未提交命令."),
	SessionHTMLExportFailed:                                               message("Session HTML export failed.", "会话 HTML 导出失败."),
	SessionHTMLExportTimedOut:                                             message("Session HTML export timed out.", "会话 HTML 导出超时."),
	SessionDeletedButFailedClearReferences:                                message("Session deleted, but failed to clear saved references.", "会话已删除, 但清理保存的引用失败."),
	SessionDeletedButAliasReferencesUnverified:                            message("Session deleted, but %d saved alias paths could not be verified for cleanup. Their references were kept.", "会话已删除, 但无法确认 %d 个已保存别名路径可安全清理. 已保留这些别名的引用."),
	SessionDeletionReportedButNotVerified:                                 message("OMP reported deletion, but the result could not be verified. Saved references were kept. Refresh the picker and check the session before trying again.", "OMP 报告已删除, 但无法验证结果. 已保留保存的引用. 再次尝试前请刷新选择器并检查会话."),
	SessionDeleted:                                                        message("Session deleted.", "会话已删除."),
	SessionExportFailed:                                                   message("Session export failed.", "会话导出失败."),
	SessionExportTooLargeSendThroughTelegram:                              message("Session export is too large to send through Telegram.", "会话导出文件过大, 无法通过 Telegram 发送."),
	SessionMigrationUnresolved:                                            message("Session migration is unresolved.", "会话迁移尚未解决."),
	SessionMigrationUnresolvedCannotCreateSwitchBindings:                  message("Session migration is unresolved. Cannot create or switch bindings.", "会话迁移尚未解决. 不能新建或切换绑定."),
	SessionMigrationUnresolvedExportUnavailableUseMigrateRecoverFirst:     message("Session migration is unresolved. Export is unavailable. Use /migrate recover first.", "会话迁移尚未解决, 不能导出. 请先使用 /migrate recover 恢复."),
	SessionMigrationUnresolvedSessionSelectionExportUnavailableUseMigrate: message("Session migration is unresolved. Session selection and export are unavailable. Use /migrate recover first.", "会话迁移尚未解决, 不能选择或导出会话. 请先使用 /migrate recover 恢复."),
	MigrationUnresolvedCannotDeleteBinding:                                message("Session migration is unresolved. The binding cannot be deleted. Use /migrate recover first.", "会话迁移尚未解决, 不能删除绑定. 请先使用 /migrate recover 恢复."),
	MigrationUnresolvedCannotDeleteOtherBinding:                           message("Session migration is unresolved. The binding cannot be deleted. Use /migrate recover in that conversation first.", "会话迁移尚未解决, 不能删除绑定. 请先在对应会话使用 /migrate recover 恢复."),
	SessionMigrationUnresolvedUseMigrateRecoverRecoverExplicitly:          message("Session migration is unresolved. Use /migrate recover to recover explicitly.", "会话迁移尚未解决. 使用 /migrate recover 显式恢复."),
	SessionNamed: message("Session named: %s", "会话已命名: %s"),
	SettingsChangeInterruptedResultCouldNotConfirmed:  message("Settings change interrupted. The result could not be confirmed.", "设置修改已中断. 无法确认结果."),
	ShowCancelPendingBridgeTasks:                      message("Manage task queue", "管理任务队列"),
	ShowSessionModelContextSpeedQueue:                 message("Show session, model, context, speed and queue", "查看会话, 模型, 上下文, 速度和队列"),
	CommandHelp:                                       message("Show usage help", "显示使用帮助"),
	StartNewOmpSessionExistingFilesSessionHistoryWill: message("Start a new omp session in: %s?\nExisting files and session history will be preserved.", "在 %s 中启动新的 omp 会话?\n现有文件和会话历史将保留."),
	Starting: message("Starting", "启动中"),
	StateChangedDuringDiagnosticsRunDoctorAgain: message("State changed during diagnostics. Run /doctor again.", "诊断期间状态发生变化. 请重新运行 /doctor."),
	StatusValue: message("**Status:** %s", "**状态:** %s"),
	SteeringFailedCurrentTaskMayNotIncludeInstruction:                   message("Steering failed. The current task may not include that instruction.", "引导失败. 当前任务可能未包含该指令."),
	SteeringOutcomeUncertainWillNotReplayedAutomatically:                message("Steering outcome is uncertain and will not be replayed automatically.", "引导结果不确定, 不会自动重放."),
	SteeringStateCouldNotConfirmedTaskOutcomeUncertainWill:              message("Steering state could not be confirmed. The task outcome is uncertain and will not be replayed automatically.", "无法确认引导状态. 任务结果不确定, 不会自动重放."),
	SteeringInterruptedTaskOutcomeUncertainWillNotReplayedAutomatically: message("Steering was interrupted. The task outcome is uncertain and will not be replayed automatically.", "引导已中断. 任务结果不确定, 不会自动重放."),
	Stop:               message("Stop", "停止"),
	StopTaskClearQueue: message("Stop task and clear queue", "停止任务并清空队列"),
	Stopping:           message("Stopping", "正在停止"),
	Storage:            message("Storage", "存储"),
	SubmissionFailedOutcomeUncertainTaskWillNotReplayedAutomatically: message("Submission failed or its outcome is uncertain. This task will not be replayed automatically. The session was kept open.", "提交失败或结果不确定. 此任务不会自动重放. 会话保持打开."),
	TaskNoLongerQueued:            message("Task is no longer queued.", "任务已不在队列中."),
	TaskCancelledBeforeCompletion: message("Task was cancelled before completion.", "任务在完成前已取消."),
	Telegram:                      message("Telegram", "Telegram"),
	AbortRequestFailed:            message("The abort request failed.", "中止请求失败."),
	InstanceLimitReached:          message("The active instance limit has been reached.", "已达到活动实例上限."),
	AutoresearchControlStillLoadingNoCommandSubmitted:                     message("The autoresearch control is still loading. No command was submitted.", "自动研究控制仍在加载. 未提交命令."),
	ConfirmationCouldNotDeliveredOmpStateUncertainWillNot:                 message("The confirmation could not be delivered to omp. Its state is uncertain and will not be replayed automatically. The session was kept open.", "无法向 omp 发送确认. 状态不确定, 不会自动重放. 会话保持打开."),
	ConversationBecameBusyUseResumeAgainWhenIdle:                          message("The conversation became busy. Use /resume again when it is idle.", "会话已变为忙碌状态. 请在空闲时重新使用 /resume."),
	ConversationBusyUseAgainAfterTaskQueueFinish:                          message("The conversation is busy. Use %s again after the task and queue finish.", "会话忙碌中. 请在任务和队列完成后重新使用 %s."),
	InstanceClosedSessionPreserved:                                        message("The instance is closed. The session has been preserved.", "实例已关闭. 会话已保留."),
	MigrationOperationStillRunningUseStopStopRuntimeBefore:                message("The migration operation is still running. Use /stop to stop the runtime before explicitly recovering.", "迁移操作仍在执行. 先使用 /stop 停止 Runtime, 再显式恢复."),
	ModelSelectionUnavailableOpenModelChooseAgain:                         message("The model selection is unavailable. Open /model to choose again.", "模型选项不可用. 请打开 /model 重新选择."),
	ModelSwitchCouldNotConfirmedUseStatusCheckActual:                      message("The model switch could not be confirmed. Use /status to check the actual model before retrying.", "无法确认模型切换结果. 请先使用 /status 检查实际模型, 再重试."),
	NumberOptionsUnsupportedDialogCanceled:                                message("The number of options is unsupported. The dialog was canceled.", "不支持此选项数量. 对话框已取消."),
	OmpRequestFailedTaskOutcomeUncertainWillNotReplayed:                   message("The omp request failed. The task outcome is uncertain and will not be replayed automatically. The session was kept open.", "omp 请求失败. 任务结果不确定, 不会自动重放. 会话保持打开."),
	OmpSessionOperationStillLoading:                                       message("The omp session operation is still loading.", "omp 会话操作仍在加载."),
	OmpSessionOperationStillLoadingWaitFinish:                             message("The omp session operation is still loading. Wait for it to finish.", "omp 会话操作仍在加载中. 请等待完成."),
	PreviousRecoveryProcessStillExitingWaitReapedBeforeExplicitly:         message("The previous recovery process is still exiting. Wait for it to be reaped before explicitly recovering. The same session will not be started concurrently.", "上一次恢复进程仍在退出. 等待回收后再显式恢复, 不会并发启动同一会话."),
	ProjectPathMustAccessibleDirectory:                                    message("The project path must be an accessible directory.", "项目路径必须是可访问的目录."),
	QueuedNativeCommandNoLongerAvailableCanceledNotSent:                   message("The queued native command is no longer available. It was canceled and was not sent as a model prompt.", "排队的原生命令已不可用. 已取消该命令, 未将其作为模型提示词发送."),
	SkillAliasUnavailable:                                                 message("This skill alias is unavailable or ambiguous in this session. Check the skill name and use /skill:<name>. Nothing was sent to OMP.", "当前会话中的 Skill 别名不可用或有歧义. 请核对名称并使用 /skill:<名称>. 未向 OMP 发送任务."),
	CommandAliasAmbiguous:                                                 message("Multiple OMP commands share this alias. Type the original command with hyphens. Nothing was sent to OMP.", "此别名对应多个 OMP 命令. 请直接输入带连字符的原生命令. 未向 OMP 发送任务."),
	ResumedSessionDidNotMatchRequestedOmpSessionID:                        message("The resumed session did not match the requested omp session ID.", "恢复的会话与请求的 omp 会话 ID 不匹配."),
	SavedBindingChangedUseAgain:                                           message("The saved binding changed. Use %s again.", "已保存的绑定已更改. 请重新使用 %s."),
	SavedBindingChangedUseBindingsRefresh:                                 message("The saved binding changed. Use /bindings to refresh.", "已保存的绑定已更改. 请使用 /bindings 刷新."),
	SavedBindingChangedUseExportAgain:                                     message("The saved binding changed. Use /export again.", "已保存的绑定已更改. 请重新使用 /export."),
	SavedBindingChangedUseResumeAgain:                                     message("The saved binding changed. Use /resume again.", "已保存的绑定已更改. 请重新使用 /resume."),
	SavedOmpSessionFileWorkingDirectoryUnavailableSoStartup:               message("The saved omp session file or working directory is unavailable, so startup restore was skipped. Use /new to start a new session.", "保存的 omp 会话文件或工作目录不可用, 已跳过启动恢复. 使用 /new 开始新会话."),
	SavedSessionDeletedUsedElsewhereNoOMPProcessStarted:                   message("The saved session is being deleted or used elsewhere. No OMP process was started.", "已保存的会话正在删除或被其他对话使用. 未启动 OMP 进程."),
	SelectedSessionNotWorkingDirectory:                                    message("The selected session is not in this working directory.", "所选会话不在此工作目录中."),
	SessionListChangedUseResumeAgain:                                      message("The session list changed. Use /resume again.", "会话列表已变更. 请重新使用 /resume."),
	SessionNameChangeCouldNotConfirmedUseStatusCheck:                      message("The session name change could not be confirmed. Use /status to check before retrying.", "无法确认会话名称变更. 重试前请使用 /status 检查."),
	SessionOperationStillLoading:                                          message("The session operation is still loading.", "会话操作仍在加载中."),
	SessionStartedButTelegramTopicTitleCouldNotUpdated:                    message("The session started, but the Telegram topic title could not be updated.", "会话已启动, 但无法更新 Telegram 话题标题."),
	ThinkingLevelChangeCouldNotConfirmedOpenThinkingCheck:                 message("The thinking level change could not be confirmed. Open /thinking to check before retrying.", "无法确认思考级别修改结果. 请先打开 /thinking 检查, 再重试."),
	ThinkingSelectionUnavailableOpenThinkingChooseAgain:                   message("The thinking selection is unavailable. Open /thinking to choose again.", "思考级别选项不可用. 请打开 /thinking 重新选择."),
	WorkingDirectoryUnavailableNoSessionsLoaded:                           message("The working directory is unavailable. No sessions were loaded.", "工作目录不可用. 未加载任何会话."),
	WorkspaceRootMustAbsolutePath:                                         message("The workspace root must be an absolute path.", "工作区根目录必须是绝对路径."),
	ThereNoUnresolvedMigration:                                            message("There is no unresolved migration.", "没有待解决的迁移."),
	ThinkingLevel:                                                         message("Thinking level: %s", "思考级别: %s"),
	ThinkingLevelOMPAdjustedRequestedLevel:                                message("Thinking level: %s (OMP adjusted the requested %s level)", "思考级别: %s (OMP 调整了请求的 %s 级别)"),
	ActionExpired:                                                         message("This action has expired", "此操作已过期"),
	BotSupportsPrivateChatsTelegramTopicsGroupsUseInside:                  message("This bot supports private chats and Telegram topics. In groups, use it inside a topic.", "此机器人支持私聊和 Telegram 话题. 在群组中请在话题内使用."),
	OmpSessionAlreadyActiveConversation:                                   message("This omp session is already active in this conversation.", "此 omp 会话已在当前对话中运行."),
	OmpSessionAlreadySelectedRuntimeReleased:                              message("This session is already selected in this conversation. OMP is released; sending a message will resume it.", "当前对话已绑定此会话. OMP 进程已释放, 发送消息即可恢复."),
	OmpSessionUnavailableAlreadyUseAnotherConversation:                    message("This omp session is unavailable or already in use by another conversation.", "此 omp 会话不可用或已被其他对话使用."),
	SavedSessionUseAnotherConversationRunStatusThereClose:                 message("This saved session is in use by another conversation. Run /status there, or /close that instance before using /resume here.", "此已保存的会话正被其他对话使用. 请在那里运行 /status, 或先 /close 该实例再在此使用 /resume."),
	SessionActiveAnotherConversationCloseInstanceFirst:                    message("This session is active in another conversation. Close that instance first.", "此会话正在另一个对话中运行. 请先关闭该实例."),
	SessionActiveIdentityStillRestoredWaitWorkFinishBefore:                message("This session is active or its identity is still being restored. Wait for that work to finish before deleting it.", "此会话正在运行或仍在恢复身份. 请等待相关工作完成后再删除."),
	SessionAlreadyRunningAnotherConversationCloseInstanceFirstUse:         message("This session is already running in another conversation. Close that instance first, or use a full session ID.", "此会话已在其他对话中运行. 请先关闭该实例, 或使用完整会话 ID."),
	SessionDeletedTryAgainAfterOperationFinishes:                          message("This session is being deleted. Try again after the operation finishes.", "此会话正在删除. 请在操作完成后重试."),
	SessionCurrentlyActiveAnotherConversationCloseInstanceBeforeExporting: message("This session is currently active in another conversation. Close that instance before exporting it.", "此会话正在另一个对话中运行. 请先关闭该实例再导出."),
	SessionCurrentlyActiveProcessedAnotherConversationOperationNoDeletion: message("This session is currently active or being processed in another conversation or operation. No deletion was started. Stop or close it, or wait for the work to finish, then retry.", "此会话正在另一个对话或操作中运行或处理. 未开始删除. 请停止或关闭会话, 或等待工作完成后重试."),
	SessionCurrentlyActiveProcessedAnotherConversationNoDeletionStarted:   message("This session is currently active or being processed in another conversation. No deletion was started. Stop or close it there, or wait for the operation to finish, then retry.", "此会话正在另一个对话中运行或处理. 未开始删除. 请在该对话中停止或关闭会话, 或等待操作完成后重试."),
	SessionCurrentlyActiveProcessedConversationNoDeletionStartedStop:      message("This session is currently active or being processed in this conversation. No deletion was started. Stop or close it, or wait for the operation to finish, then retry.", "此会话正在当前对话中运行或处理. 未开始删除. 请停止或关闭会话, 或等待操作完成后重试."),
	SessionCurrentlyExportedTryAgainAfterExportFinishes:                   message("This session is currently being exported. Try again after that export finishes.", "此会话正在导出. 请等待导出完成后重试."),
	TooManyCycleRolesTelegramMenuUseModelProvider:                         message("Too many cycle roles for a Telegram menu. Use /model provider/model.", "循环角色过多, 无法放入 Telegram 菜单. 请使用 /model provider/model."),
	Tools:                       message("**Tools:**", "**工具:**"),
	Topic:                       message("Topic %d", "话题 %d"),
	Unpin:                       message("Unpin", "取消置顶"),
	Untitled:                    message("Untitled", "无标题"),
	Update:                      message("Update", "更新"),
	CommandUsage:                message("Usage: %s", "用法: %s"),
	InvalidPresetNumber:         message("Invalid preset number.", "预设编号无效."),
	HelpUnknown:                 message("No help available here. Use `/help` for Bridge commands. Native help requires an active session with a ready command list.", "当前没有可用的命令帮助. 用 `/help` 查看 Bridge 命令. 查询原生命令需要当前会话正在运行且命令列表已就绪."),
	HelpDeliveryFailed:          message("Could not confirm delivery of native command help. Try again later.", "无法确认原生命令帮助是否已送达. 请稍后重试."),
	HelpPending:                 message("Native command help is still being sent. Try again shortly.", "上一条原生命令帮助仍在发送, 请稍后重试."),
	HelpHelp:                    message("`/help` lists Bridge commands. Use `/help goal` or `/help /goal` for details. Native commands and aliases are looked up in the active session only.", "`/help` 列出 Bridge 命令. 用 `/help goal` 或 `/help /goal` 查看详情. 原生命令和别名只查当前运行的会话."),
	HelpNew:                     message("Without arguments, reuse the last directory or the workspace root. Otherwise specify a workspace name, absolute path or `~/path`.", "不带参数时使用上次的目录或工作区根目录. 也可指定工作区名称, 绝对路径或 `~/path`."),
	HelpStop:                    message("Stops the current task and background tans and clears queued tasks. A paused goal is retained. Use `/goal resume` to continue it.", "中断当前任务和后台 Tan, 并清空排队任务. 已暂停的目标会保留, 可用 `/goal resume` 继续."),
	HelpFollowup:                message("During a task, plain text may steer the current run. Use `/followup <message>` to queue a separate task instead.", "任务运行期间, 普通消息可能会引导当前任务. 用 `/followup <message>` 将消息作为独立任务排队."),
	HelpQueue:                   message("Cancel removes only the selected waiting task. `/stop` interrupts the current task and clears the queue.", "取消按钮只移除选中的等待任务. `/stop` 会中断当前任务并清空队列."),
	HelpReview:                  message("Queues a separate review task. Arguments are passed to OMP's `/review` command.", "审查作为独立任务排队. 参数转交给 OMP 原生 `/review` 命令."),
	HelpClose:                   message("Closes this topic's OMP session without deleting the workspace or saved history. Use `/resume` to reopen a saved session.", "关闭当前对话的 OMP 会话, 不删除工作目录或已保存的历史. 用 `/resume` 重新打开已保存的会话."),
	HelpName:                    message("Renames only the OMP session. Use `/title <title>` to rename the Telegram topic.", "只修改 OMP 会话名称. 要修改 Telegram 话题标题, 请用 `/title <title>`."),
	HelpTitle:                   message("Renames only the Telegram topic. In a supergroup, the bot needs permission to manage topics. Use `/name <name>` for the OMP session.", "只修改 Telegram 话题标题. 在超级群组中, 机器人需要有管理话题的权限. 要修改 OMP 会话名称, 请用 `/name <name>`."),
	HelpThinking:                message("Run `/thinking` while idle and choose a level with the buttons. A typed level is not accepted.", "空闲时发送 `/thinking`, 用按钮选择思考级别. 不支持直接输入级别参数."),
	HelpCompact:                 message("While idle, `/compact` immediately asks OMP to compact this session's context. It does not start a new session.", "空闲时发送 `/compact` 会立即请求 OMP 压缩当前会话的上下文, 不会新建会话."),
	HelpHandoff:                 message("Use `/handoff --local` to save a brief without calling a model. For a model summary, use `/handoff` with optional instructions instead. Both require an idle session and an empty queue. `/migrate` transfers context to a new session.", "空闲且队列为空时使用 `/handoff --local` 保存本地交接摘要, 不调用模型. 需要模型总结时使用 `/handoff`, 可附加要求. 两者不能混用. `/migrate` 将上下文迁入新会话."),
	HelpGoal:                    message("`/goal <objective>` - Start a goal. `/goal set <objective>` starts a goal or replaces an active one.\n`/goal`, `/goal show` or `/goal status` - Show the goal.\n`/goal pause` - Pause an active goal while idle. `/stop` interrupts running work and clears the queue.\n`/goal resume` - Continue a paused goal.\n`/goal budget <N>` or `/goal budget off` - Change or remove the token limit.\n`/goal off` or `/goal drop` - Remove the goal. Remove a paused goal before replacing it.\n\nGoal changes require an idle session, an empty queue and autoresearch off.", "`/goal <objective>` - 启动目标. `/goal set <objective>` 可启动或替换活动目标.\n`/goal`, `/goal show` 或 `/goal status` - 查看目标.\n`/goal pause` - 空闲时暂停活动目标. `/stop` 会中断正在运行的任务并清空队列.\n`/goal resume` - 继续已暂停的目标.\n`/goal budget <N>` 或 `/goal budget off` - 设置或移除 token 预算.\n`/goal off` 或 `/goal drop` - 移除目标. 替换已暂停的目标前须先移除它.\n\n变更目标时, 会话须空闲, 队列须为空且自动研究已关闭."),
	GoalUsage:                   message("Usage: /goal <objective> | set <objective> | show | pause | resume | off | budget <N|off>", "用法: /goal <目标> | set <目标> | show | pause | resume | off | budget <N|off>"),
	GoalNotActive:               message("An active goal is required. Check /goal status.", "需要活动中的目标. 请检查 /goal status."),
	GoalPaused:                  message("OMP goal paused.", "已暂停 OMP 目标."),
	GoalBudget:                  message("OMP goal token budget: %s", "OMP 目标 token 预算: %s"),
	ThinkingAuto:                message("auto", "自动"),
	ThinkingPersistent:          message("persistent", "持续"),
	NoThinkingLevels:            message("This model has no adjustable thinking level.", "此模型没有可调的思考级别."),
	ThinkingConfiguredEffective: message("Thinking: %s\nCurrent effective level: %s", "思考: %s\n当前有效级别: %s"),
	TodoProgress:                message("**TODO:** %d/%d", "**待办:** %d/%d"),
	HandoffLocalEmpty:           message("No recorded task is available for a local handoff.", "当前会话没有可生成本地交接摘要的任务记录."),
	PlanReset:                   message("Plan mode was reset. No pending work will be replayed. Choose `/plan on` for planning or `/plan off` for normal execution, then resend your task.", "计划模式已重置. 等待中的任务不会自动执行. 请发送 `/plan on` 重新制定计划, 或 `/plan off` 确认普通执行, 然后重新发送任务."),
	PlanChoiceConfirmed:         message("Confirmed `%s`. Please resend your task.", "已确认 `%s`. 请重新发送任务."),
	PlanPreviewOutside:          message("The session stores its plan outside this workspace. Approval canceled. For a new session, configure `--session-dir` inside the workspace.", "当前会话的计划存储在工作区外, 已取消审批. 如需预览, 请为新会话配置位于工作区内的 `--session-dir`."),
	PlanConflict:                message("Plan mode and autoresearch cannot run together. Disable the active mode and check `/status` first.", "计划模式和自动研究不能同时运行. 请先关闭已启用的模式并用 `/status` 确认."),
	PlanPreview:                 message("Plan for review", "待审核计划"),
	PlanPreviewPrompt:           message("Review the full plan before deciding. Sending it here shares it with everyone in this conversation.", "决定前请查看完整计划. 发送后当前对话中的所有人都能看到计划内容."),
	PlanPreviewSend:             message("Show full plan here", "在此查看完整计划"),
	PlanPreviewFailed:           message("Cannot safely show the complete plan. Approval canceled.", "无法安全展示完整计划. 已取消审批."),
	PlanPreviewChanged:          message("The plan changed or is no longer available. Approval canceled.", "计划已变更或已不可用. 已取消审批."),
	GoalTokensUsed:              message("Tokens used: %d", "已用 token: %d"),
	GoalTokensRemaining:         message("Tokens remaining: %d", "剩余 token: %d"),
	GoalTimeUsed:                message("Cumulative time: %s", "累计用时: %s"),
	Context: contextMessages{
		Command:      message("Show context token usage by category", "按类别查看上下文 token 用量"),
		Help:         message("Show OMP's estimated token counts, compaction reserve and free space without calling the model. Category details require OMP 19.9.0 or later.", "查看 OMP 估算的分类 token 用量, 压缩预留和剩余空间, 不调用模型. 分类明细需要 OMP 19.9.0 或更高版本."),
		Title:        message("Context: %s", "上下文: %s"),
		Unavailable:  message("Category details unavailable. Requires OMP 19.9.0 or later and a known context window.", "分类明细不可用. 需要 OMP 19.9.0 或更高版本, 且模型上下文窗口已知."),
		System:       message("System prompt", "系统提示词"),
		Instructions: message("Instruction files", "指令文件"),
		Skills:       message("Skills", "技能"),
		Builtin:      message("Built-in tools", "内置工具"),
		Custom:       message("Custom tools", "自定义工具"),
		User:         message("User / developer messages", "用户和开发者消息"),
		Assistant:    message("Assistant messages", "助手消息"),
		Thinking:     message("Assistant thinking", "助手思考"),
		Calls:        message("Tool calls", "工具调用"),
		Output:       message("Tool output", "工具输出"),
		Other:        message("Other", "其他"),
		Buffer:       message("Compaction reserve", "压缩预留"),
		Free:         message("Free", "剩余可用"),
	},
	StatusModelPreset:                        message("Model preset: %s", "模型预设: %s"),
	StatusAutoCompact:                        message("Auto compact: %s%%", "自动压缩: %s%%"),
	StatusPrepareCompact:                     message(" (prepare: %s%%)", " (准备: %s%%)"),
	StatusTodoPlan:                           message("Todo: %s | Plan: %s", "待办: %s | 计划: %s"),
	StatusGoal:                               message("Goal: %s", "目标: %s"),
	StatusGoalActive:                         message("Active", "进行中"),
	StatusGoalLimited:                        message("Budget limited", "预算受限"),
	StatusGoalComplete:                       message("Complete", "已完成"),
	StatusGoalDropped:                        message("Dropped", "已移除"),
	StatusFastUnsupported:                    message("unsupported", "不支持"),
	StatusResearchUnknown:                    message("Autoresearch: n/a", "自动研究: 不可用"),
	StatusExtendedContext:                    message("Extended context: on", "扩展上下文: 开启"),
	StatusAdvisor:                            message("Advisor: %s", "顾问: %s"),
	StatusAdvisorCount:                       message(" | %d configured", " | 已配置 %d"),
	StatusComputerActive:                     message("Computer use: loaded", "电脑操作: 已加载"),
	GuidedGoalCommand:                        message("Start a guided goal interview", "引导创建目标"),
	LoopCommand:                              message("Run a bounded OMP loop", "运行有上限的 OMP 循环"),
	HelpLoop:                                 message("`/loop 3 check the build` or `/loop 10m check the build` - Repeat a plain prompt while idle. Use `/loop off` to end repetition after this turn. Shell conditions and waiting for a later prompt are not supported.", "`/loop 3 检查构建` 或 `/loop 10m 检查构建` - 空闲时循环执行普通提示. `/loop off` 在当前轮结束后停止循环. 不支持 Shell 条件或等待下一条消息作为提示."),
	LoopStatus:                               message("Loop: %s", "循环: %s"),
	LoopRemaining:                            message("%d remaining", "剩余 %d 次"),
	LoopOff:                                  message("Loop mode is off.", "循环已关闭."),
	LoopUnavailable:                          message("Use an idle session with no active goal or autoresearch and a supported OMP command.", "请使用支持此命令的空闲 OMP 会话, 且没有活动目标或自动研究."),
	ManagedDirect:                            message("Send this command directly, not as a follow-up or attachment.", "请直接发送此命令, 不要通过排队追加或附件提交."),
	BackgroundTans:                           message("Background tasks: %d", "后台任务: %d"),
	NativeRunFailed:                          message("OMP did not confirm a safe end to this run. The runtime was retired without replay.", "OMP 未确认任务已安全结束. 已释放运行时, 不会自动重放."),
	HelpResume:                               message("Use `/resume` to browse sessions or provide the OMP session ID directly.", "使用 `/resume` 浏览会话, 或直接指定 OMP 会话 ID."),
	HelpArgs:                                 message("Use `/args` to list presets or `/args 1` to select the first preset while idle.", "使用 `/args` 查看预设, 或在空闲时用 `/args 1` 选择第一个预设."),
	HelpExport:                               message("Use `/export` for JSONL or `/export html` for an HTML viewer. Omit the OMP session ID to open the picker. Exports may contain secrets.", "使用 `/export` 导出 JSONL, `/export html` 导出 HTML. 省略 OMP 会话 ID 时打开选择菜单. 导出内容可能包含敏感信息."),
	HelpBindings:                             message("Use `/bindings old` to show closed bindings first, oldest first within each group.", "使用 `/bindings old` 优先显示已关闭的绑定, 各组内最久未使用的排在前面."),
	HelpModel:                                message("Use `/model` to choose a role or specify `provider/model` to switch directly while idle.", "使用 `/model` 选择模型角色, 或在空闲时指定 `provider/model` 直接切换."),
	HelpFast:                                 message("Use `/fast` to toggle, or specify `on`, `ultra` or `off`. OMP determines model support.", "使用 `/fast` 切换, 或指定 `on`, `ultra` 或 `off`. 模型是否支持由 OMP 决定."),
	HelpMove:                                 message("Specify an absolute path to an existing directory. Project files are not moved.", "请指定已有目录的绝对路径. 不会移动项目文件."),
	HelpMigrate:                              message("`/migrate` - Transfer context to a new session.\n`/migrate recover old` - Restore the source session.\n`/migrate recover <id>` - Verify a full session ID.\n`/migrate recover <file>` - Verify an absolute session file path.", "`/migrate` - 将上下文迁入新会话.\n`/migrate recover old` - 恢复原会话.\n`/migrate recover <id>` - 核验完整会话 ID.\n`/migrate recover <file>` - 核验会话文件的绝对路径."),
	HelpLang:                                 message("Use `/lang` to show the current language. `/lang en` and `/lang zh` change it for all chats and topics.", "使用 `/lang` 查看当前语言. `/lang en` 和 `/lang zh` 会切换所有聊天和话题的界面语言."),
	UseMigrateRecoverOldRestoreSourceSession: message("Use /migrate recover old to restore the source session.", "恢复源会话请使用 /migrate recover old."),
	UseSingleWorkspaceNameAbsoluteProjectPathPath:         message("Use a single workspace name, an absolute project path, or ~/path.", "请使用单个工作区名称, 项目绝对路径或 ~/path."),
	UseWorkspaceNameAbsoluteProjectPathPath:               message("Use a workspace name, an absolute project path, or ~/path.", "请使用工作区名称, 项目绝对路径或 ~/path."),
	WARN:                                                  message("WARN", "警告"),
	WaitCurrentSessionExportFinishBeforeChangingName:      message("Wait for the current session export to finish before changing its name.", "请等待当前会话导出完成后再更改名称."),
	WaitCurrentSessionExportFinish:                        message("Wait for the current session export to finish.", "请等待当前会话导出完成."),
	WaitCurrentTaskQueueFinishBeforeChangingModelSettings: message("Wait for the current task and queue to finish before changing model settings.", "请等待当前任务和队列完成后再修改模型设置."),
	WaitCurrentTaskQueueFinishBeforeDeletingSession:       message("Wait for the current task and queue to finish before deleting a session.", "请等待当前任务和队列完成后再删除会话."),
	WaitCurrentTaskQueueFinishBeforeExporting:             message("Wait for the current task and queue to finish before exporting.", "请等待当前任务和队列完成后再导出."),
	WaitCurrentTaskQueueFinishBeforeHandoff:               message("Wait for the current task and queue to finish before handoff.", "请等待当前任务和队列完成后再交接."),
	WaitCurrentTaskQueueFinishBeforeSelectingSession:      message("Wait for the current task and queue to finish before selecting a session.", "请等待当前任务和队列完成后再选择会话."),
	WaitCurrentTaskFinishBeforeChangingModelSettings:      message("Wait for the current task to finish before changing model settings.", "请等待当前任务完成后再修改模型设置."),
	Workspace: message("Workspace", "工作区"),
	WorkspacePathsCannotContainControlCharacters: message("Workspace paths cannot contain control characters.", "工作区路径不能包含控制字符."),
	DetailedStatus:         message("Workspace: %s\nSession: %s\n\nModel: %s", "工作区: %s\n会话: %s\n\n模型: %s"),
	StatusModelSettings:    message("Thinking: %s | Fast: %s", "思考: %s | 快速模式: %s"),
	StatusContext:          message("Context: %s", "上下文: %s"),
	StatusActivity:         message("Queued: %d | Speed: %s", "排队: %d | 速度: %s"),
	StatusRunning:          message("Running", "运行中"),
	StatusCompacting:       message("Compacting", "压缩中"),
	StatusIdle:             message("Idle: %s", "空闲: %s"),
	StatusUnknownActivity:  message("Activity: n/a", "运行状态: 不可用"),
	AlbumNoAttachments:     message("album has no attachments", "相册没有附件"),
	UnsupportedAlbumMember: message("album member is not a photo, video or document", "相册项目不是照片, 视频或文档"),
	AttachmentTooLarge:     message("File exceeds the 20 MB download limit. Please compress or split it and resend.", "文件超过 20 MB 下载限制. 请压缩或分割后重新发送."),
	AttachmentMissingFileIDExceedsMBDownloadLimit: message("attachment is missing a file ID or exceeds the 20 MB download limit", "附件缺少文件 ID 或超过 20 MB 下载限制"),
	AutoresearchSessionActiveAnotherConversation:  message("autoresearch session is active in another conversation", "自动研究会话正在另一个对话中运行"),
	AutoresearchSessionDeletedUsedElsewhere:       message("autoresearch session is being deleted or used elsewhere", "自动研究会话正在被删除或在其他位置使用"),
	CannotCreateAttachmentDirectory:               message("cannot create attachment directory", "无法创建附件目录"),
	CannotMarkAttachmentDirectory:                 message("cannot mark attachment directory", "无法标记附件目录"),
	CannotOpenAttachmentDirectory:                 message("cannot open attachment directory", "无法打开附件目录"),
	CannotOpenIncomingAttachmentDirectory:         message("cannot open incoming attachment directory", "无法打开传入附件目录"),
	CannotPersistAttachmentPreparationMarker:      message("cannot persist attachment preparation marker", "无法持久化附件准备标记"),
	CannotReadDownloadedAttachment:                message("cannot read downloaded attachment", "无法读取已下载的附件"),
	CannotSaveIncomingAttachmentSessionOwner:      message("cannot save incoming attachment session owner", "无法保存传入附件的会话归属."),
	Completed:                                     message("completed", "已完成"),
	RuntimeConnected:                              message("connected", "已连接"),
	CountUnavailable:                              message("count unavailable", "计数不可用"),
	DataDirectoryNotWritable:                      message("data directory is not writable", "数据目录不可写"),
	DirectoryUnavailable:                          message("directory unavailable", "目录不可用"),
	ExecutableCheckFailed:                         message("executable check failed", "可执行文件检查失败"),
	Failed:                                        message("failed", "失败"),
	Fast:                                          message("fast %s", "快速模式 %s"),
	FreeSpaceUnavailable:                          message("free space unavailable", "可用空间不可获取"),
	High:                                          message("high", "高"),
	InconsistentInternalRuntimeState:              message("inconsistent internal runtime state", "内部运行时状态不一致"),
	InvalidRuntimeConfiguration:                   message("invalid runtime configuration", "运行时配置无效"),
	Low:                                           message("low", "低"),
	Max:                                           message("max", "最大"),
	Medium:                                        message("medium", "中"),
	Minimal:                                       message("minimal", "最低"),
	Unavailable:                                   message("n/a", "不可用"),
	New:                                           message("new", "新建"),
	No:                                            message("no", "否"),
	NoneSelected:                                  message("none selected", "未选择"),
	NotSelected:                                   message("not selected", "未选择"),
	Off:                                           message("off", "关闭"),
	OmpDidNotRestoreSavedSessionFileInstanceClosed:                        message("omp did not restore the saved session file. The instance has been closed.", "omp 未恢复已保存的会话文件. 实例已关闭."),
	OmpDidNotRestoreSavedSessionIdentityInstanceClosed:                    message("omp did not restore the saved session identity. The instance has been closed.", "omp 未恢复已保存的会话标识. 实例已关闭."),
	OmpEndedWithoutConfirmedTextResultTaskOutcomeUncertain:                message("omp ended without a confirmed text result. The task outcome is uncertain and will not be replayed automatically.", "omp 已结束, 但没有确认的文本结果. 任务结果不确定, 不会自动重放."),
	OmpOutputLimitReached:                                                 message("omp stopped at the model output limit. The task may be incomplete and will not be replayed automatically.", "omp 因模型输出长度限制而停止. 任务可能未完成, 不会自动重放."),
	OmpExitedDuringAutoresearchTaskOutcomeUncertainWillNot:                message("omp exited during autoresearch. The task outcome is uncertain and will not be replayed automatically.", "omp 在自动研究期间退出. 任务结果不确定, 不会自动重放."),
	OmpExitedWhileSteeringTaskOutcomeUncertainWillNot:                     message("omp exited while steering. The task outcome is uncertain and will not be replayed automatically.", "omp 在引导期间退出. 任务结果不确定, 不会自动重放."),
	OmpExitedTaskOutcomeUncertainWillNotReplayedAutomatically:             message("omp exited. The task outcome is uncertain and will not be replayed automatically. The session was kept open.", "omp 已退出. 任务结果不确定, 不会自动重放. 会话保持打开."),
	OmpNoSavedSessionsWorkingDirectory:                                    message("omp has no saved sessions in this working directory.", "此工作目录中没有已保存的 omp 会话."),
	OmpIdleButNoConfirmedTerminalResultReceivedTask:                       message("omp is idle but no confirmed terminal result was received. The task outcome is uncertain and will not be replayed automatically.", "omp 已空闲, 但未收到已确认的最终结果. 任务结果不确定, 不会自动重放."),
	OmpIdleButSteeringCompletionCouldNotConfirmedTask:                     message("omp is idle but steering completion could not be confirmed. The task outcome is uncertain and will not be replayed automatically.", "omp 已空闲, 但无法确认引导已完成. 任务结果不确定, 不会自动重放."),
	OmpReadyWorkspaceSession:                                              message("omp is ready.\nWorkspace: %s\nSession: %s", "omp 已就绪.\n工作目录: %s\n会话: %s"),
	OmpRejectedCompaction:                                                 message("omp rejected compaction.", "omp 拒绝了压缩."),
	OmpRejectedHandoff:                                                    message("omp rejected the handoff.", "omp 拒绝了交接."),
	OmpReportedTaskFailedBeforeProducingConfirmedResultReason:             message("omp reported that the task failed before producing a confirmed result. Reason: %s The task outcome is uncertain and will not be replayed automatically.", "omp 报告任务在产生确认结果前失败. 原因: %s 任务结果不确定, 不会自动重放."),
	OmpReportedTaskFailedBeforeProducingConfirmedResultTask:               message("omp reported that the task failed before producing a confirmed result. The task outcome is uncertain and will not be replayed automatically.", "omp 报告任务在产生确认结果前失败. 任务结果不确定, 不会自动重放."),
	OmpReportedTaskRateLimitedModelProviderTaskOutcome:                    message("omp reported that the task was rate-limited by the model provider. The task outcome is uncertain and will not be replayed automatically.", "omp 报告任务受到模型提供商限流. 任务结果不确定, 不会自动重放."),
	OmpReturnedUnsupportedSessionID:                                       message("omp returned an unsupported session ID.", "omp 返回了不支持的会话 ID."),
	OmpSelectedDifferentWorkingDirectoryInstanceClosed:                    message("omp selected a different working directory. The instance has been closed.", "omp 选择了不同的工作目录. 实例已关闭."),
	OmpSNativeSteeringQueueRemainedIdleTooLong:                            message("omp's native steering queue remained idle too long. The task outcome is uncertain and will not be replayed automatically.", "omp 的原生引导队列空闲时间过长. 任务结果不确定, 不会自动重放."),
	OmpTelegramDiagnostics:                                                message("omp-telegram diagnostics", "omp-telegram 诊断"),
	On:                                                                    message("on", "开启"),
	RuntimeReleased:                                                       message("released", "已释放"),
	ReleasedSessionFileUnavailable:                                        message("released session file unavailable", "已释放会话的文件不可用"),
	Resume:                                                                message("resume", "恢复"),
	SavedAutoresearchOwnerUnavailableRestoreSessionFileWorkingDirectory:   message("saved autoresearch owner is unavailable; restore its session file and working directory before disabling", "保存的自动研究所属会话不可用; 请先恢复其会话文件和工作目录, 再禁用"),
	SavedAutoresearchSessionUnavailableRestoreSessionFileWorkingDirectory: message("saved autoresearch session is unavailable; restore its session file and working directory before disabling", "保存的自动研究会话不可用; 请先恢复其会话文件和工作目录, 再禁用"),
	SavedSessionFileUnavailable:                                           message("saved session file is unavailable", "已保存的会话文件不可用"),
	SessionHistoryNotPersistedYet:                                         message("session history not persisted yet", "会话历史尚未持久化"),
	ResearchInstanceLimitReached:                                          message("the active instance limit has been reached", "已达到运行实例数上限"),
	Unknown:                                                               message("unknown", "未知"),
	Xhigh:                                                                 message("xhigh", "极高"),
	Yes:                                                                   message("yes", "是"),
	GatewayRestartedWhilePreviousTaskActiveInterruptedNotResubmitted:      message("⚠️ Gateway restarted while the previous task was active. It was interrupted and was not resubmitted.", "⚠️ 网关在上一个任务执行期间重启. 任务已中断, 未重新提交."),
}
