package bridge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"omp-telegram/internal/config"
	"omp-telegram/internal/i18n"
	"omp-telegram/internal/logging"
	"omp-telegram/internal/media"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

type Bridge struct {
	cfg                  config.Config
	version              string
	db                   *store.Store
	tg                   *telegram.Client
	bot                  telegram.User
	log                  *slog.Logger
	telegramLog          *slog.Logger
	storeLog             *slog.Logger
	mediaLog             *slog.Logger
	rpcLog               *slog.Logger
	slots                chan struct{}
	argsMu               sync.Mutex
	argsPresets          [][]string
	argsFingerprint      string
	argsIndex            int
	topicArgsIndices     map[target]int
	wg                   sync.WaitGroup
	fatal                chan error
	mediaSlots           chan struct{}
	resumeSlots          chan struct{}
	sessionMu            sync.Mutex
	sessionClaims        map[string]sessionClaim
	exportClaims         map[*worker]string
	deleteClaims         map[*worker]string
	bindingsEpoch        atomic.Uint64
	btwDeliveries        sync.Map // Inbox ID -> *btwDelivery, only while its worker owns the session.
	incomingMu           sync.Mutex
	incomingInUse        map[string]struct{}
	ctx                  context.Context
	workerExits          chan workerExit
	forgetRequests       chan bindingForgetRequest
	commandMenus         commandMenuState
	languageMu           sync.Mutex
	interfaceLanguage    atomic.Uint32
	providerUsage        providerUsageCache
	previews             previewMessages
	sub2api              sub2apiBridge
	quickActionsOnce     sync.Once
	quickActionsInstance string
}
type incoming struct {
	id       int64
	msg      *telegram.Message
	callback *telegram.CallbackQuery
}
type target struct{ chat, thread int64 }

type workerExit struct {
	key    target
	worker *worker
}

type bindingForgetRequest struct {
	key        target
	generation int64
	session    bool
	source     *worker
}

type bindingForgetResult struct {
	status  i18n.Message
	binding *store.Binding
	ok      bool
}

const deliveryWorkerCount = 4

const maxAssistantOutputBytes = 4 << 20
const maxFinalReplyBytes = 1 << 20
const maxFinalReplyMessages = 32

func supportedConversation(m *telegram.Message) bool {
	return m != nil && (m.MessageThreadID != 0 || m.Chat.Type == "private")
}

func updateSender(u telegram.Update) (*telegram.Message, int64) {
	if u.CallbackQuery != nil {
		return u.CallbackQuery.Message, u.CallbackQuery.From.ID
	}
	if u.Message != nil && u.Message.From != nil {
		return u.Message, u.Message.From.ID
	}
	return u.Message, 0
}

type queued struct {
	id              int64
	user            int64
	busyRetries     int
	replyTo         int64
	text            string
	displayText     string
	kind            queuedInputKind
	nativeName      string
	nativeSession   string
	commandAlias    string // Revalidate the original Telegram alias before dispatch.
	bridgeReview    bool   // Explicit /review, not raw followup or attachment text.
	strictCommand   bool   // Configured shortcuts must never fall back to model input.
	reply           *telegram.Message
	finalAction     *finalActionDispatch
	images          []media.Image
	albumKey        albumKey
	album           bool
	preparing       bool
	mediaGeneration int64
	mediaAttempt    uint64
	cancel          context.CancelFunc
	directory       string
}

// pendingSubmission tracks a prompt whose acknowledgment has not arrived yet.
// Events read in that window are held so pre-admission activity cannot be
// attributed to the prompt being submitted.
type pendingSubmission struct {
	q             queued
	held          [][]byte
	heldBytes     int
	uiObserved    bool
	stopRequested bool          // Owned by this attempt, even while Stop checks research mode.
	firstEvent    atomic.Uint64 // First possible event after acquiring the RPC writer.
	cutoff        omp.EventCutoff
	ackTimer      *time.Timer
}

// The worker owns each received frame. The transport returns its credits
// on receipt, so account for the retained allocation until the ACK is handled.
func (p *pendingSubmission) hold(raw []byte) bool {
	if len(p.held) >= omp.MaxRPCBufferedEvents || cap(raw) > omp.MaxRPCBufferedBytes-p.heldBytes {
		return false
	}
	p.heldBytes += cap(raw)
	p.held = append(p.held, raw)
	return true
}

const (
	maxBusySubmissionAttempts = 4
	maxBusyProbeErrors        = 5
	busyProbeBackoffBase      = 500 * time.Millisecond
	busyProbeBackoffMax       = 8 * time.Second
)

type albumKey struct {
	group string
	user  int64
}

type pendingAlbum struct {
	key       albumKey
	ownerID   int64
	startedAt time.Time
	version   uint64
	messages  []telegram.Message
	caption   string
	reply     *telegram.Message
	timer     *time.Timer
}

type albumEvent struct {
	key     albumKey
	version uint64
}

type confirmation struct {
	finalAction                     *finalActionDispatch
	action, uiID, method            string
	uiTitle                         string
	uiHistory                       string
	uiQuestion                      askQuestion
	uiPages                         []selectionPage
	uiClientID                      uint64
	workspace                       string
	exportFormat                    string
	ompArgs                         []string
	argsPresetIndex                 int
	argsFingerprint                 string
	options                         []string
	expires                         time.Time
	generation, active              int64
	epoch                           uint64
	turn                            uint64
	user                            int64
	messageID                       int64
	sessions                        []omp.SessionSummary
	nativeSessions                  []omp.SessionSummary
	pickerOptions                   []resumePickerOption
	pinnedSessions                  map[string]struct{}
	models                          []omp.ModelRole
	thinkingModel                   omp.Model
	thinkingAdvertised              bool
	bindings                        []store.BindingListEntry
	bindingsOld                     bool
	deleteBot                       int64
	deleteChat                      int64
	deleteThread                    int64
	deleteGeneration                int64
	deleteRunning                   bool
	page, argsPage, argsChoiceCount int
	uiSelectMenu                    bool
	autoresearchText                string
}

type nativeSelectionReceipt struct {
	messageID          int64
	text               string
	clientID           uint64
	generation, active int64
	turn               uint64
}

type runtimeState uint8

const (
	runtimeReleased runtimeState = iota
	runtimeStarting
	runtimeConnected
)

type taskState struct {
	active, activeReplyTo int64
	owner                 int64
	rootEpoch             uint64
	awaitingContinuation  bool
	busy                  bool
	askCancelReceipt      bool
	reviewCancelled       bool
	uiStopped             bool
	activeInputKind       queuedInputKind
	planReview            *planReview
}

type controlOperation uint8

const (
	controlNone controlOperation = iota
	controlAbort
	controlStatus
	controlName
	controlModel
	controlNative
	controlArgs
)

type sessionOperation uint8

const (
	sessionOperationNone sessionOperation = iota
	sessionOperationCompact
	sessionOperationHandoff
)

type progressTransport struct {
	finishing          bool
	previewBusy        bool
	previewEpoch       uint64
	previewCancel      context.CancelFunc
	previewReplyTo     int64
	previewID          int64
	previewStopToken   string
	progressSuppressed bool
	lastPreview        string
	lastPauseRevision  uint32
	previewRetirement  *previewRetirement
}

type runtimeLifecycle struct {
	runtime         runtimeState
	runtimeResuming bool
	restoring       bool
}

type worker struct {
	b      *Bridge
	log    *slog.Logger
	key    target
	input  chan incoming
	client *omp.Client
	// Cross-worker deletion checks distinguish a live runtime from a retained logical claim.
	sessionRuntimeActive   atomic.Bool
	sessionRuntimeStarting atomic.Bool
	launchArgs             []string
	selectedRole           confirmedModelRole
	configuredThinking     string
	plan                   planGuard
	modelFallbackNoticeID  uint64
	binding                store.Binding
	startIntent            *store.StartIntent
	migration              *store.Migration
	migrationCancel        context.CancelFunc
	migrationClientID      uint64
	migrationAttempt       uint64
	migrationStartup       *migrationStartup
	migrationRuntimeCancel context.CancelFunc
	migrationRun           *migrationRun
	migrationResults       chan migrationResult
	sessionID              string
	claimedSession         string
	runtimeLifecycle
	queue  []queued
	stream strings.Builder
	assistantDelivery
	taskState
	externalTurn                bool
	externalAssistant           string
	pendingSubmission           *pendingSubmission
	busyRetryID                 int64
	busyRetryAt                 time.Time
	busyProbeActive             bool
	busyProbeErrors             int
	turn                        uint64
	steers                      map[string]steerRequest
	deferredSteers              []deferredSteer
	steerFence                  steerFence
	goalCommand                 *goalCommand
	activeAttachmentDir         string
	rootRequestID               string
	nativeCatalog               nativeCommandCatalog
	nativeHelp                  nativeHelpDelivery
	research                    autoresearchState
	nativeControl               *nativeControlRequest
	workspaceMove               *workspaceMoveRequest
	autoSessionName             *autoSessionNameRequest
	autoSessionNameFence        *autoSessionNameRequest
	autoSessionNameReady        bool
	autoSessionNameInput        incoming
	autoSessionNameInputPending bool
	ask                         *askRequest
	uiSeen                      map[string]struct{}
	askSending                  int
	followupInputs              map[string]followupInput
	forceReplyMu                sync.Mutex
	forceReplyTail              chan struct{}
	forceReplyPrompts           map[int64]int64
	argsApply                   *argsApplyRequest
	argsResuming                bool
	resumeFailed                bool
	progressTransport
	compacting             bool
	progress               progressState
	progressNative         progressNativeState
	replyStatus            replyStatusState
	providerUsage          providerUsageState
	sub2api                sub2apiUsageState
	operations             chan operationResult
	albums                 map[albumKey]*pendingAlbum
	rpcOperations          []rpcOperation
	rpcOperationActive     bool
	rpcOperationClientID   uint64
	rpcExitPendingClientID uint64
	rpcEventsConsumed      uint64
	rpcLastAgentStart      uint64
	statusCancel           context.CancelFunc
	modelMenuID            int64
	topicRenameResults     chan topicRenameResult
	topicRenamePending     bool
	albumEvents            chan albumEvent
	albumVersion           uint64
	albumSuppressed        map[albumKey]time.Time
	background             sync.WaitGroup
	controlOp              controlOperation
	nameStopDeadline       time.Time
	statusReleaseClientID  uint64
	sessionOp              sessionOperation
	lastActivity           time.Time
	lastLogicalActivity    time.Time

	lastIntentRetentionCheck time.Time

	lastTyping          time.Time
	typingCancel        context.CancelFunc
	idleProbe           idleProbeState
	lastAssistant       *terminalAssistant
	previewResult       chan previewResult
	confirms            map[string]confirmation
	finalAction         *finalActionDispatch
	resumeFinalAction   *finalActionDispatch
	uiSelection         nativeSelectionReceipt
	keyboardCleanup     chan int64
	stopCallbackReplies chan stopCallbackReply
	mediaResults        chan mediaResult
	mediaPreparationSeq uint64
	sendResults         chan sendResult
	hostRequests        map[string]context.CancelFunc
	hostBatch           *hostToolBatch
	hostDeferred        map[string]rpcEvent
	resumeResults       chan resumeListResult
	resumeCancel        context.CancelFunc
	resumeRequest       uint64
	exportResults       chan exportResult
	exportCancel        context.CancelFunc
	exportRequest       uint64
	exportingSession    string
	deleteResults       chan sessionDeleteResult
	deleteCancel        context.CancelFunc
	deleteContext       context.Context
	deleteRequest       uint64
	bindingNameResults  chan bindingNamesResult
	bindingNameCancel   context.CancelFunc
	bindingNameRequest  uint64
	updateResult        <-chan string
	btw                 btwState
	pause               pauseState
	tan                 tanState
	doctorResults       chan doctorResult
	doctorCancel        context.CancelFunc
	doctorRequest       uint64
	forgetRequests      chan bindingForgetRequest
	forgetResults       chan bindingForgetResult
	forgetPending       bool
	forgetConfirmation  *confirmation

	ctx           context.Context
	cancel        context.CancelFunc
	exitMu        sync.Mutex
	exitRequested bool
}

type terminalAssistant struct {
	StopReason                 string
	SchemaFailed               bool
	ErrorMessage               string
	ErrorClassificationMessage string
	ErrorStatus                int
}

// Retirement follows an initial Send even when its acknowledgment arrives after rotation.
type previewRetirement struct {
	mu      sync.Mutex
	retired bool
	firstID int64
	parts   int
}

type previewResult struct {
	id            int64
	taskID        int64
	created       bool
	text          string
	stopToken     string
	pauseRevision uint32
	generation    int64
	turn          uint64
	epoch         uint64
	err           error
	retirement    *previewRetirement
}

const (
	maxActiveTools       = 6
	maxToolNameUnits     = 64
	maxToolDetailUnits   = 100
	maxToolDetailsUnits  = 1600
	maxPreviewUnits      = 2200
	maxProgressUnits     = 3500
	progressInitialDelay = 3 * time.Second
)

var logicalWorkerIdleTimeout = 5 * time.Minute

type progressState struct {
	StartedAt    time.Time
	ActiveTools  map[string]progressTool
	RecentTools  []progressToolResult
	EarlierTools int
	Retrying     bool
	Thinking     thinkingPreview
	Todo         todoProgress
	NativeStatus string
}

type thinkingPreview struct {
	active  bool
	summary string
}

type progressTool struct {
	ID         string
	Name       string
	Args       string
	Detail     string
	DetailKind i18n.Message
	StartedAt  time.Time
}

type progressToolResult struct {
	Name       string
	Args       string
	Detail     string
	DetailKind i18n.Message
	Duration   time.Duration
	Failed     bool
}

type operationResult struct {
	finalAction *finalActionDispatch
	generation  int64
	active      int64
	turn        uint64
	clientID    uint64
	events      uint64
	kind        string
	data        json.RawMessage
	message     string
	meta        any
	cancelled   bool
	err         error
}

func uncertainOperationOutcome(err error, cancelled bool) bool {
	if err != nil {
		return omp.ClassifyError(err) != "rejected"
	}
	return cancelled
}

type rpcOperation struct {
	finalAction *finalActionDispatch
	generation  int64
	active      int64
	turn        uint64
	clientID    uint64
	kind        string
	call        func(context.Context) (json.RawMessage, error)
	orderedCall func(context.Context) (json.RawMessage, uint64, error)
	message     string
	meta        any
}
type topicRenameResult struct {
	generation        int64
	manual            bool
	err               error
	persistenceFailed bool
}

type callbackResult bool

const (
	callbackDone      callbackResult = true
	callbackUncertain callbackResult = false
)

type rpcEvent struct {
	Type                  string          `json:"type"`
	ID                    string          `json:"id"`
	Status                string          `json:"status"`
	SessionSettled        *bool           `json:"sessionSettled"`
	Goal                  *nativeGoal     `json:"goal"`
	Method                string          `json:"method"`
	TargetID              string          `json:"targetId"`
	Arguments             json.RawMessage `json:"arguments"`
	ThinkingLevel         string          `json:"thinkingLevel"`
	Configured            *string         `json:"configured"`
	Title                 string          `json:"title"`
	Approval              bool            `json:"approval"`
	PlanFilePath          string          `json:"planFilePath"`
	Message               json.RawMessage `json:"message"`
	Text                  string          `json:"text"`
	Options               []string        `json:"options"`
	OptionDetails         []askOption     `json:"optionDetails"`
	Questions             []askQuestion   `json:"questions"`
	HTML                  string          `json:"html"`
	Secret                bool            `json:"secret"`
	Placeholder           string          `json:"placeholder"`
	Prefill               *string         `json:"prefill"`
	AgentInvoked          *bool           `json:"agentInvoked"`
	IsTerminal            *bool           `json:"isTerminal"`
	Success               bool            `json:"success"`
	Command               string          `json:"command"`
	ToolName              string          `json:"toolName"`
	ToolCallID            string          `json:"toolCallId"`
	IsError               bool            `json:"isError"`
	AssistantMessageEvent struct {
		Type, Delta  string
		ContentIndex *int `json:"contentIndex"`
	} `json:"assistantMessageEvent"`
	Messages     []message `json:"messages"`
	MessageCount *int      `json:"messageCount"`
}

type message struct {
	Role                       string          `json:"role"`
	ModelID                    string          `json:"model"`
	Provider                   string          `json:"provider"`
	Duration                   *float64        `json:"duration"`
	Usage                      *messageUsage   `json:"usage"`
	Content                    json.RawMessage `json:"content"`
	StopReason                 string          `json:"stopReason"`
	StopDetails                json.RawMessage `json:"stopDetails"`
	ErrorMessage               string          `json:"errorMessage"`
	ErrorClassificationMessage string          `json:"errorClassificationMessage"`
	ErrorStatus                int             `json:"errorStatus"`
}

type messageUsage struct {
	Input         *int64 `json:"input"`
	Output        *int64 `json:"output"`
	CacheRead     *int64 `json:"cacheRead"`
	CacheWrite    *int64 `json:"cacheWrite"`
	TotalTokens   *int64 `json:"totalTokens"`
	ContextTokens *int64 `json:"contextTokens"`
	Orchestration *struct {
		Input     *int64 `json:"input"`
		Output    *int64 `json:"output"`
		CacheRead *int64 `json:"cacheRead"`
	} `json:"orchestration"`
}

type terminalResult int

const (
	terminalDone terminalResult = iota
	terminalUncertain
	terminalCancelled
)

type bridgeCommand struct {
	Command     string
	Usage       string
	Description i18n.Message
	Detail      i18n.Message
}

var botCommands = []bridgeCommand{
	{Command: "new", Usage: "[name|path]", Description: i18n.Msg.NewSessionNewNameProjectPath, Detail: i18n.Msg.HelpNew},
	{Command: "stop", Description: i18n.Msg.StopTaskClearQueue, Detail: i18n.Msg.HelpStop},
	{Command: "pause", Usage: "[on|off]", Description: i18n.Pause.Command, Detail: i18n.Pause.Help},
	{Command: "tan", Usage: "<work>", Description: i18n.Tan.Command, Detail: i18n.Tan.Help},
	{Command: "followup", Usage: "<message>", Description: i18n.Msg.QueuePromptAfterCurrentTask, Detail: i18n.Msg.HelpFollowup},
	{Command: "btw", Usage: "[question|cancel]", Description: i18n.Msg.BtwCommand, Detail: i18n.Msg.HelpBtw},
	{Command: "queue", Description: i18n.Msg.ShowCancelPendingBridgeTasks, Detail: i18n.Msg.HelpQueue},
	{Command: "resume", Usage: "[id]", Description: i18n.Msg.ChoosePinOmpSessionWorkingDirectory, Detail: i18n.Msg.HelpResume},
	{Command: "args", Usage: "[number]", Description: i18n.Msg.SelectOMPArgumentPresetArgsNumber, Detail: i18n.Msg.HelpArgs},
	{Command: "review", Usage: "[args]", Description: i18n.Msg.RunOmpReviewReviewArguments, Detail: i18n.Msg.HelpReview},
	{Command: "close", Description: i18n.Msg.CloseOmpKeepWorkspaceSession, Detail: i18n.Msg.HelpClose},
	{Command: "export", Usage: "[html] [id]", Description: i18n.Msg.ExportOmpSessionExportHtmlSessionId, Detail: i18n.Msg.HelpExport},
	{Command: "bindings", Usage: "[old]", Description: i18n.Msg.ListSavedBindingsBindingsOld, Detail: i18n.Msg.HelpBindings},
	{Command: "status", Description: i18n.Msg.ShowSessionModelContextSpeedQueue},
	{Command: "context", Description: i18n.Msg.Context.Command, Detail: i18n.Msg.Context.Help},
	{Command: "doctor", Description: i18n.Msg.RunSafeDiagnostics},
	{Command: "update", Description: i18n.Msg.CheckBridgeVersion, Detail: i18n.Msg.HelpUpdate},
	{Command: "name", Usage: "<name>", Description: i18n.Msg.NameOmpSessionNameTitle, Detail: i18n.Msg.HelpName},
	{Command: "title", Usage: "<title>", Description: i18n.Msg.RenameTelegramTopicTitle, Detail: i18n.Msg.HelpTitle},
	{Command: "model", Usage: "[provider/model]", Description: i18n.Msg.ChooseCycleRoleModelProviderModel, Detail: i18n.Msg.HelpModel},
	{Command: "thinking", Description: i18n.Msg.ChooseThinkingLevelSession, Detail: i18n.Msg.HelpThinking},
	{Command: "fast", Usage: "[on|ultra|off]", Description: i18n.Msg.ToggleNativeFastMode, Detail: i18n.Msg.HelpFast},
	{Command: "goal", Usage: "[objective|set|show|status|pause|resume|budget|off|drop]", Description: i18n.Msg.GoalCommand, Detail: i18n.Msg.HelpGoal},
	{Command: "guided_goal", Usage: "[brief]", Description: i18n.Msg.GuidedGoalCommand},
	{Command: "loop", Usage: "<count|duration> <prompt> | off", Description: i18n.Msg.LoopCommand, Detail: i18n.Msg.HelpLoop},
	{Command: "move", Usage: "<path>", Description: i18n.Msg.MoveCurrentSessionWorkspace, Detail: i18n.Msg.HelpMove},
	{Command: "compact", Description: i18n.Msg.CompactContextWhileIdle, Detail: i18n.Msg.HelpCompact},
	{Command: "handoff", Usage: "[--local|instructions]", Description: i18n.Msg.RunNativeHandoffHandoffInstructions, Detail: i18n.Msg.HelpHandoff},
	{Command: "migrate", Usage: "[recover (old|<id>|<file>)]", Description: i18n.Msg.MigrateContextMigrateRecoverOldSessionIdSessionFile, Detail: i18n.Msg.HelpMigrate},
	{Command: "lang", Usage: "[en|zh]", Description: i18n.Msg.Language.CommandDescription, Detail: i18n.Msg.HelpLang},
	{Command: "help", Usage: "[command]", Description: i18n.Msg.CommandHelp, Detail: i18n.Msg.HelpHelp},
}

const pendingInputBatchSize = 256

func Run(ctx context.Context, cfg config.Config, db *store.Store, logs *logging.Registry, version string) (runErr error) {
	if logs == nil {
		return errors.New("logging registry required")
	}
	log := logs.Logger(logging.Bridge)
	telegramLog := logs.Logger(logging.Telegram)
	storeLog := logs.Logger(logging.Store)
	mediaLog := logs.Logger(logging.Media)
	rpcLog := logs.Logger(logging.RPC)
	tg := telegram.New(cfg.Token, telegramLog)
	var bot telegram.User
	var err error
	var delay time.Duration
	for {
		bot, err = tg.GetMe(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			break
		}
		info := telegram.ClassifyError(err)
		// A gateway can return an invalid Bot API response with no Telegram error code.
		retryable := info.Reason == "transport_failed" || info.Reason == "timeout" || info.Reason == "rate_limited" ||
			info.Reason == "api_error" && (info.Code == 0 || info.Code == http.StatusRequestTimeout || info.Code >= 500 && info.Code <= 599)
		if !retryable {
			logTelegramFailure(telegramLog, slog.LevelError, "telegram_identity_failed", "telegram identity lookup failed", err)
			return err
		}
		delay = nextPollDelay(delay, info.RetryAfter)
		logTelegramFailure(telegramLog, slog.LevelWarn, "telegram_identity_retry", "telegram identity lookup failed; retrying", err, slog.Duration("retry_in", delay))
		if !waitPollBackoff(ctx, delay) {
			return nil
		}
	}
	if err = db.CheckBot(bot.ID); err != nil {
		storeLog.Error("bot consistency check failed", "event", "bot_check_failed", "error_kind", "persistence")
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	b := &Bridge{cfg: cfg, version: version, db: db, tg: tg, bot: bot, log: log, telegramLog: telegramLog, storeLog: storeLog, mediaLog: mediaLog, rpcLog: rpcLog, slots: make(chan struct{}, cfg.MaxWorkers), fatal: make(chan error, 1), mediaSlots: make(chan struct{}, 2), resumeSlots: make(chan struct{}, 2), ctx: ctx, workerExits: make(chan workerExit), forgetRequests: make(chan bindingForgetRequest, 16)}
	if err := b.initializeArgsSelection(); err != nil {
		cancel()
		storeLog.Error("OMP argument selection load failed", "event", "omp_args_selection_failed", "error_kind", "persistence")
		return err
	}
	if err := b.initializeLanguage(); err != nil {
		cancel()
		storeLog.Error("interface language read failed", "event", "language_read_failed", "error_kind", "persistence")
		return err
	}
	b.bootstrapCommandMenus(ctx)
	// Command menus improve discoverability but are not required for polling.
	registered := 0
	for _, language := range []string{"", "zh"} {
		if err = tg.SetCommands(ctx, localizedCommands(nil, b.language()), language); err != nil {
			if ctx.Err() == nil {
				logTelegramFailure(telegramLog, slog.LevelWarn, "telegram_commands_failed", "telegram command registration failed", err, slog.String("language_code", language))
			}
			continue
		}
		registered++
	}
	if registered > 0 {
		telegramLog.Info("telegram command menu registered", "event", "command_menu_registered", "languages", registered)
	}

	defer func() {
		cancel()
		b.wg.Wait()
		if err := b.cancelPendingPrompts("shutdown"); err != nil && runErr == nil {
			runErr = err
		}
	}()
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.runCommandMenus(ctx)
	}()
	b.reconcileProgressCleanup(ctx)
	workers := map[target]*worker{}
	if err := b.restoreWorkers(ctx, workers); err != nil {
		return err
	}
	b.cleanupDatabase(ctx)
	b.wg.Add(deliveryWorkerCount + 2)
	if cfg.DatabaseRetentionDays > 0 {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.runDatabaseJanitor(ctx)
		}()
	}
	go func() {
		defer b.wg.Done()
		b.runProgressJanitor(ctx, progressCleanupInterval)
	}()
	for range deliveryWorkerCount {
		go func() {
			defer b.wg.Done()
			if err := b.deliver(ctx); err != nil {
				b.fail(err)
			}
		}()
	}
	wake := make(chan struct{}, 1)
	var pollBackoff time.Duration
	go func() {
		defer b.wg.Done()
		for ctx.Err() == nil {
			offset, err := db.Offset()
			if err != nil {
				b.storeLog.Error("database offset failed", "event", "inbox_read_failed", "reason", "offset", "error_kind", "persistence")
				b.fail(err)
				return
			}
			updates, err := tg.GetUpdates(ctx, offset)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logTelegramFailure(b.telegramLog, slog.LevelWarn, "poll_failed", "telegram polling failed", err)
				pollBackoff = nextPollDelay(pollBackoff, telegram.ClassifyError(err).RetryAfter)
				if !waitPollBackoff(ctx, pollBackoff) {
					return
				}
				continue
			}
			pollBackoff = 0
			for _, u := range updates {
				var err error
				m, user := updateSender(u)
				if m == nil || !cfg.Authorized(user, m.Chat.ID) {
					err = db.AcceptIgnored(u.UpdateID)
				} else {
					b.sanitizeInboxUpdate(&u)
					var raw []byte
					raw, err = json.Marshal(u)
					if err == nil {
						err = db.Accept(u.UpdateID, raw)
					}
				}
				if err != nil {
					b.storeLog.Error("update persistence failed", "event", "inbox_state_write_failed", "reason", "accept", "error_kind", "persistence")
					b.fail(err)
					return
				}
			}
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}()
	delivered := map[int64]bool{}
	pendingCursor := int64(-1)
	var pendingHighWater int64
	pendingCycleActive := false
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if len(delivered) > 0 {
			ids := make([]int64, 0, len(delivered))
			for id := range delivered {
				ids = append(ids, id)
			}
			unsettled, err := db.UnsettledIDs(ids)
			if err != nil {
				b.storeLog.Error("input state read failed", "event", "inbox_read_failed", "reason", "unsettled_ids", "error_kind", "persistence")
				return err
			}
			for id := range delivered {
				if _, ok := unsettled[id]; !ok {
					delete(delivered, id)
				}
			}
		}
		if !pendingCycleActive {
			offset, err := db.Offset()
			if err != nil {
				b.storeLog.Error("database offset failed", "event", "inbox_read_failed", "reason", "offset", "error_kind", "persistence")
				return err
			}
			pendingCursor = -1
			pendingHighWater = offset - 1
			pendingCycleActive = true
		}
		inputs, err := db.PendingAfter(pendingCursor, pendingHighWater, pendingInputBatchSize)
		if err != nil {
			b.storeLog.Error("pending input read failed", "event", "inbox_read_failed", "reason", "pending", "error_kind", "persistence")
			return err
		}
		if len(inputs) == 0 {
			pendingCursor = -1
			pendingHighWater = 0
			pendingCycleActive = false
		} else {
			pendingCursor = inputs[len(inputs)-1].ID
			if pendingCursor >= pendingHighWater {
				pendingCycleActive = false
			}
		}
		blocked := make(map[target]bool)
		for _, in := range inputs {
			if delivered[in.ID] {
				continue
			}
			var u telegram.Update
			if json.Unmarshal(in.Raw, &u) != nil {
				if err = db.Mark(in.ID, "ignored"); err != nil {
					b.storeLog.Error("input state persistence failed", "event", "inbox_state_write_failed")
					return err
				}
				continue
			}
			m, user := updateSender(u)
			if m == nil || !cfg.Authorized(user, m.Chat.ID) {
				if err = db.Mark(in.ID, "ignored"); err != nil {
					b.storeLog.Error("input state persistence failed", "event", "inbox_state_write_failed")
					return err
				}
				continue
			}
			if !supportedConversation(m) {
				notice := b.tr(i18n.Msg.BotSupportsPrivateChatsTelegramTopicsGroupsUseInside)
				if err = db.Enqueue(m.Chat.ID, 0, notice); err != nil {
					b.storeLog.Error("unsupported conversation reply failed", "event", "outbox_write_failed")
					return err
				}
				if err = db.Mark(in.ID, "done"); err != nil {
					b.storeLog.Error("input state persistence failed", "event", "inbox_state_write_failed")
					return err
				}
				continue
			}
			key := target{m.Chat.ID, m.MessageThreadID}
			if blocked[key] {
				continue
			}
			w := workers[key]
			if w != nil && w.exitRequestedState() {
				blocked[key] = true
				continue
			}
			if w == nil {
				binding, bindingErr := b.bindingForWorker(key)
				if bindingErr != nil {
					b.storeLog.Error("session binding read failed", "event", "binding_read_failed", "reason", "worker", "error_kind", "persistence")
					return bindingErr
				}
				w = b.launchWorker(ctx, key, binding, false, nil)
				workers[key] = w
			}
			if !w.tryInput(incoming{in.ID, m, u.CallbackQuery}) {
				blocked[key] = true
				continue
			}
			delivered[in.ID] = true

		}
		select {
		case request := <-b.forgetRequests:
			if target := workers[request.key]; target == nil || !target.tryForget(request) {
				request.reply(bindingForgetResult{status: i18n.Msg.BindingChangedBusyUseBindingsRefresh})
			}
		case exit := <-b.workerExits:
			removeExitedWorker(workers, exit)
		case <-ctx.Done():
			return nil
		case err := <-b.fatal:
			return err
		case <-wake:
		case <-tick.C:
		}
	}
}

const progressCleanupInterval = time.Minute

func (b *Bridge) runProgressJanitor(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.reconcileProgressCleanup(ctx)
		}
	}
}

const databaseJanitorInterval = 24 * time.Hour

func (b *Bridge) cleanupDatabase(ctx context.Context) {
	if b.cfg.DatabaseRetentionDays == 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -b.cfg.DatabaseRetentionDays)
	result, err := b.db.CleanupMessages(ctx, cutoff.Unix())
	for _, path := range result.AttachmentPaths {
		if removeErr := removeOutboxSnapshot(filepath.Join(b.cfg.DataDir, "attachments", "outbox"), path); removeErr != nil {
			b.storeLog.Warn("database cleanup snapshot removal failed", "event", "snapshot_cleanup_failed")
		}
	}
	if err != nil {
		if ctx.Err() == nil {
			b.storeLog.Warn("database cleanup failed", "event", "cleanup_failed")
		}
		return
	}
	b.reconcileOutboxSnapshots(ctx, cutoff)
	var incomingCount int
	if b.cfg.DataDir != "" {
		cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		incomingCount, err = b.cleanupIncomingAttachments(cleanupCtx, cutoff)
		cancel()
		if err != nil && ctx.Err() == nil {
			b.storeLog.Warn("incoming attachment cleanup failed", "event", "cleanup_failed", "error_kind", "filesystem")
		}
	}
	if result.Inbox != 0 || result.Outbox != 0 || result.Followups != 0 || incomingCount != 0 {
		b.storeLog.Info("database cleanup completed", "event", "cleanup_completed", "inbox_count", result.Inbox, "outbox_count", result.Outbox, "followup_count", result.Followups, "incoming_count", incomingCount)
	}
}

func (b *Bridge) runDatabaseJanitor(ctx context.Context) {
	ticker := time.NewTicker(databaseJanitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.cleanupDatabase(ctx)
		}
	}
}

func removeOutboxSnapshot(spoolRoot, path string) error {
	rel, err := filepath.Rel(spoolRoot, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	root, err := os.OpenRoot(spoolRoot)
	if err != nil {
		return nil
	}
	defer root.Close()
	if err = root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (b *Bridge) reconcileOutboxSnapshots(ctx context.Context, cutoff time.Time) {
	paths, err := b.db.OutboxAttachmentPaths(ctx)
	if err != nil {
		if ctx.Err() == nil {
			b.storeLog.Warn("database cleanup snapshot reconciliation failed", "event", "snapshot_cleanup_failed")
		}
		return
	}
	referenced := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		referenced[path] = struct{}{}
	}
	spoolRoot := filepath.Join(b.cfg.DataDir, "attachments", "outbox")
	root, err := os.OpenRoot(spoolRoot)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && ctx.Err() == nil {
			b.storeLog.Warn("database cleanup snapshot reconciliation failed", "event", "snapshot_cleanup_failed")
		}
		return
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		b.storeLog.Warn("database cleanup snapshot reconciliation failed", "event", "snapshot_cleanup_failed")
		return
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		b.storeLog.Warn("database cleanup snapshot reconciliation failed", "event", "snapshot_cleanup_failed")
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "attachment-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if _, exists := referenced[filepath.Join(spoolRoot, entry.Name())]; exists {
			continue
		}
		if err = root.Remove(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			b.storeLog.Warn("database cleanup snapshot removal failed", "event", "snapshot_cleanup_failed")
		}
	}
}

const maxServerRetryDelaySeconds int64 = 5 * 60
const maxServerDeliveryAttempts int64 = 12

func retryableServerRejection(info telegram.ErrorInfo) bool {
	if info.Uncertain {
		return false
	}
	switch info.Code {
	case http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func deliveryRetryDelaySeconds(output store.Output, info telegram.ErrorInfo) int64 {
	if info.Reason == "rate_limited" {
		if info.RetryAfter > 0 {
			return int64(info.RetryAfter)
		}
		return 1
	}
	attemptCount := output.AttemptCount
	if retryableServerRejection(info) {
		attemptCount = output.ServerRetryCount + 1
	}
	delay := int64(1)
	for attempt := int64(1); attempt < attemptCount && delay < maxServerRetryDelaySeconds; attempt++ {
		delay *= 2
	}
	if delay > maxServerRetryDelaySeconds {
		return maxServerRetryDelaySeconds
	}
	return delay
}

func (b *Bridge) deliver(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := b.deliverAssistantHeader(ctx); err != nil {
			return err
		}
		if err := b.deliverFinalActions(ctx); err != nil {
			return err
		}
		o, err := b.db.ClaimNextOutput(ctx, time.Now().Unix())
		if errors.Is(err, sql.ErrNoRows) {
			timer := time.NewTimer(200 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if o.ID != 0 {
				b.storeLog.Error("outbox claim state persistence failed", "event", "outbox_state_write_failed", "outbox_id", o.ID, "chat_id", o.Chat, "thread_id", o.Thread, "state", string(store.OutboxSending))
			} else {
				b.storeLog.Error("outbox claim failed", "event", "outbox_read_failed")
			}
			return err
		}
		var message telegram.Message
		var clearBtwKeyboard bool
		switch o.Kind {
		case "text":
			keyboard := finalActionKeyboard(o.FinalActions)
			side := b.btwDeliveryFor(o)
			if side != nil {
				keyboard = side.keyboardFor(o.Text)
			}
			message, err = b.tg.Send(ctx, o.Chat, o.Thread, o.Text, telegram.SendOptions{Header: o.Header, ReplyToMessageID: o.ReplyTo, Keyboard: keyboard})
			if err == nil && side != nil {
				clearBtwKeyboard = side.sent(message.MessageID, keyboard != nil)
			}
		case "photo", "document":
			_, err = b.tg.SendFile(ctx, o.Chat, o.Thread, o.Kind, o.Path, o.Name, o.Text, telegram.SendOptions{ReplyToMessageID: o.ReplyTo})
		default:
			b.storeLog.Error("unsupported outbox content kind", "event", "outbox_read_failed", "reason", "invalid_kind")
			return errors.New("unsupported outbox content kind")
		}
		state := store.OutboxDone
		retryExhausted := false
		apiCode := 0
		if err != nil {
			info := telegram.ClassifyError(err)
			apiCode = info.Code
			rateLimited := info.Reason == "rate_limited" && !info.Uncertain
			serverRejection := retryableServerRejection(info)
			if rateLimited || serverRejection {
				delay := deliveryRetryDelaySeconds(o, info)
				nextAttempt := time.Now().Unix()
				maxInt64 := int64(^uint64(0) >> 1)
				if delay > maxInt64-nextAttempt {
					nextAttempt = maxInt64
				} else {
					nextAttempt += delay
				}
				if serverRejection {
					serverRetryCount, exhausted, retryErr := b.db.RetryServerOutput(o.ID, nextAttempt, maxServerDeliveryAttempts)
					if retryErr != nil {
						b.storeLog.Error("outbox retry state persistence failed", "event", "outbox_state_write_failed", "outbox_id", o.ID, "chat_id", o.Chat, "thread_id", o.Thread)
						return retryErr
					}
					o.ServerRetryCount = serverRetryCount
					retryExhausted = exhausted
					if retryExhausted {
						state = store.OutboxFailed
					}
				} else if retryErr := b.db.RetryOutput(o.ID, nextAttempt); retryErr != nil {
					b.storeLog.Error("outbox retry state persistence failed", "event", "outbox_state_write_failed", "outbox_id", o.ID, "chat_id", o.Chat, "thread_id", o.Thread, "state", string(store.OutboxPending))
					return retryErr
				}
				if !retryExhausted {
					if ctx.Err() == nil {
						event, message := "delivery_retry_scheduled", "telegram delivery deferred for retry"
						if rateLimited {
							event, message = "delivery_rate_limited", "telegram delivery deferred by rate limit"
						}
						logTelegramFailure(b.telegramLog, slog.LevelWarn, event, message, err,
							slog.Int64("outbox_id", o.ID), slog.Int64("chat_id", o.Chat), slog.Int64("thread_id", o.Thread),
							slog.String("kind", o.Kind), slog.String("state", string(store.OutboxPending)), slog.Bool("replay", true))
					}
					continue
				}
			} else {
				state = store.OutboxFailed
				if info.Uncertain {
					state = store.OutboxUncertain
				}
				if ctx.Err() == nil && info.Reason != "cancelled" {
					logTelegramFailure(b.telegramLog, slog.LevelWarn, "delivery_failed", "telegram delivery failed", err,
						slog.Int64("outbox_id", o.ID), slog.Int64("chat_id", o.Chat), slog.Int64("thread_id", o.Thread),
						slog.String("kind", o.Kind), slog.String("state", string(state)), slog.Bool("replay", false))
				}
			}
		}
		if !retryExhausted {
			if state == store.OutboxDone && (o.HeaderEditable || o.AssistantBody || o.FinalActions != "") {
				err = b.db.MarkOutputDelivered(o.ID, message.MessageID, o.Header, o.FinalActions)
			} else {
				err = b.db.MarkOutput(o.ID, state)
			}
			if err != nil {
				b.storeLog.Error("outbox state persistence failed", "event", "outbox_state_write_failed", "outbox_id", o.ID, "chat_id", o.Chat, "thread_id", o.Thread, "state", string(state))
				return err
			}
		}
		if retryExhausted {
			b.telegramLog.LogAttrs(context.Background(), slog.LevelWarn, "telegram delivery retries exhausted",
				slog.String("event", "delivery_retry_exhausted"),
				slog.Int64("outbox_id", o.ID), slog.Int64("chat_id", o.Chat), slog.Int64("thread_id", o.Thread),
				slog.String("kind", o.Kind), slog.Int64("attempt_count", o.AttemptCount), slog.Int64("server_retry_count", o.ServerRetryCount), slog.Int("api_code", apiCode))
		}
		if clearBtwKeyboard {
			// Cleanup is best-effort and must not change the persisted send result.
			cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = b.tg.ClearKeyboard(cleanupCtx, o.Chat, message.MessageID)
			cancel()
		}
		if o.InboxID != 0 {
			b.cleanupDeliveredProgress(ctx, o.InboxID)
		}
		if o.Kind != "text" {
			if removeErr := removeOutboxSnapshot(filepath.Join(b.cfg.DataDir, "attachments", "outbox"), o.Path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				b.storeLog.Warn("attachment cleanup failed", "event", "snapshot_cleanup_failed")
			}
			if state != store.OutboxDone {
				source := i18n.Msg.AttachmentDeliveryFailedWillNotReplayedAutomatically
				if state == store.OutboxUncertain {
					source = i18n.Msg.AttachmentDeliveryUncertainWillNotReplayedAutomatically
				}
				notice := b.tr(source)
				if err = b.db.Enqueue(o.Chat, o.Thread, notice); err != nil {
					b.storeLog.Error("delivery failure notice persistence failed", "event", "outbox_write_failed")
					return err
				}
			}
		}
	}
	return nil
}
func (b *Bridge) reconcileProgressCleanup(ctx context.Context) {
	messages, err := b.db.CompletedProgressMessages(0)
	if err != nil {
		b.storeLog.Warn("completed progress lookup failed", "event", "progress_cleanup_state_failed")
	} else {
		for _, message := range messages {
			b.deleteProgressMessage(ctx, message)
		}
	}
}

func (b *Bridge) cleanupDeliveredProgress(ctx context.Context, inboxID int64) {
	messages, err := b.db.CompletedProgressMessages(inboxID)
	if err != nil {
		b.storeLog.Warn("completed progress lookup failed", "event", "progress_cleanup_state_failed")
		return
	}
	for _, message := range messages {
		b.deleteProgressMessage(ctx, message)
	}
}

func (b *Bridge) deleteProgressMessage(ctx context.Context, message store.ProgressMessage) {
	if message.MessageID == 0 || ctx.Err() != nil {
		return
	}
	deleteCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := b.tg.Delete(deleteCtx, message.Chat, message.MessageID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			info := telegram.ClassifyError(err)
			permanent := !info.Uncertain && info.Code >= http.StatusBadRequest && info.Code < http.StatusInternalServerError && info.Code != http.StatusTooManyRequests
			event := "progress_cleanup_failed"
			if permanent {
				event = "progress_cleanup_abandoned"
			}
			logTelegramFailure(b.telegramLog, slog.LevelWarn, event, "progress message cleanup failed", err,
				slog.Int64("inbox_id", message.InboxID), slog.Int64("chat_id", message.Chat), slog.Int64("message_id", message.MessageID))
			if permanent {
				if err := b.db.ClearProgressMessage(message.InboxID, message.MessageID); err != nil {
					b.storeLog.Warn("progress cleanup state persistence failed", "event", "progress_cleanup_state_failed", "inbox_id", message.InboxID)
				}
			}
		}
		return
	}
	if err := b.db.ClearProgressMessage(message.InboxID, message.MessageID); err != nil {
		b.storeLog.Warn("progress cleanup state persistence failed", "event", "progress_cleanup_state_failed", "inbox_id", message.InboxID)
	}
}

func (b *Bridge) fail(err error) {
	// In-flight worker persistence can observe daemon cancellation before its
	// actor exits. That expected shutdown must not race Run's nil return.
	if b.ctx != nil && b.ctx.Err() != nil && errors.Is(err, b.ctx.Err()) {
		return
	}
	select {
	case b.fatal <- err:
	default:
	}
}

// consumerSpan belongs to the actor, including its original client and identity.
// In particular, ending a span must never restore state onto a replacement client.
type consumerSpan struct {
	client     *omp.Client
	previous   omp.ConsumerPhaseState
	log        *slog.Logger
	started    time.Time
	phase      string
	point      string
	clientID   uint64
	generation int64
	turn       uint64
	inboxID    int64
}

func (w *worker) beginConsumerPhase(phase, point string) consumerSpan {
	switch phase {
	case "idle", "input", "callback", "rpc_event", "operation", "dispatch", "tick", "result", "runtime", "store", "telegram":
	default:
		phase = "other"
	}
	s := consumerSpan{
		client: w.client, log: w.log, started: time.Now(), phase: phase, point: point,
		generation: w.binding.Generation, turn: w.turn, inboxID: w.active,
	}
	if s.client != nil {
		s.clientID = s.client.ID()
		s.previous = s.client.BeginConsumerPhase(phase)
	}
	return s
}

func (s consumerSpan) end() {
	duration := time.Since(s.started)
	if s.client != nil {
		s.client.EndConsumerPhase(s.previous)
	}
	if duration >= time.Second && s.log != nil {
		s.log.Warn("rpc consumer operation slow", "event", "rpc_consumer_slow",
			"phase", s.phase, "point", s.point, "duration_ms", duration.Milliseconds(),
			"client_id", s.clientID, "generation", s.generation, "turn", s.turn, "inbox_id", s.inboxID)
	}
}

func (w *worker) say(s string) {
	defer w.beginConsumerPhase("store", "say").end()
	for _, part := range telegram.SplitForTelegram(s, telegram.MaxMessageUTF16) {
		if e := w.b.db.Enqueue(w.key.chat, w.key.thread, part); e != nil {
			w.b.storeLog.Error("outbox write failed", "event", "outbox_write_failed")
			w.b.fail(e)
			w.cancel()
			return
		}
	}
}
func (w *worker) mark(id int64, state store.InboxState) bool {
	span := w.beginConsumerPhase("store", "mark")
	span.inboxID = id
	defer span.end()
	if id == 0 {
		return true
	}
	if e := w.b.db.Mark(id, state); e != nil {
		w.b.storeLog.Error("input state persistence failed", "event", "inbox_state_write_failed")
		w.b.fail(e)
		w.cancel()
		return false
	}
	return true
}

func (w *worker) touchLogicalActivity() {
	w.lastLogicalActivity = time.Now()
}

func (w *worker) touchActivity() {
	w.touchLogicalActivity()
	w.resetIdleProbe()
	if w.runtime == runtimeConnected && w.client != nil {
		w.lastActivity = time.Now()
	}
}

func (w *worker) markExitRequested() {
	w.exitMu.Lock()
	w.exitRequested = true
	w.exitMu.Unlock()
}

func (w *worker) exitRequestedState() bool {
	w.exitMu.Lock()
	defer w.exitMu.Unlock()
	return w.exitRequested
}

func (w *worker) tryInput(in incoming) bool {
	w.exitMu.Lock()
	defer w.exitMu.Unlock()
	if w.exitRequested {
		return false
	}
	select {
	case w.input <- in:
		return true
	default:
		return false
	}
}

func (w *worker) tryForget(request bindingForgetRequest) bool {
	w.exitMu.Lock()
	defer w.exitMu.Unlock()
	if w.exitRequested {
		return false
	}
	select {
	case w.forgetRequests <- request:
		return true
	default:
		return false
	}
}

func (w *worker) taskActive() bool { return w.active != 0 }

func (w *worker) taskRunning() bool { return w.taskActive() && w.busy }

func (w *worker) beginTask(q queued) {
	w.prepareTaskSteers(q)
	w.endAsk(true)
	w.resetSub2apiUsage()
	w.rotatePreview(0)
	w.cancelProgressNative()
	w.resetReplyStatus()
	w.providerUsage.key = providerUsageKey{}
	w.providerUsage.target = 0
	w.uiSelection = nativeSelectionReceipt{}
	w.taskState = taskState{active: q.id, activeReplyTo: q.replyTo, owner: q.user, busy: true, activeInputKind: q.kind}
	if w.client != nil {
		w.rootEpoch = w.client.CommandCatalog().Epoch
	}
	w.activeAttachmentDir = q.directory
	w.rootRequestID = ""
	w.turn++
	w.beginResearchTask(q)
}

func (w *worker) clearTask() {
	w.plan.refresh = w.plan.tracked && w.taskActive()
	if w.pendingSubmission != nil && w.pendingSubmission.q.id == w.active {
		w.pendingSubmission = nil
	}
	if w.steerFence.goal != nil || w.steerFence.run != nil {
		w.clearSteerFence()
	}
	w.cancelDeferredSteers()
	w.endAsk(true)
	w.cancelProgressNative()
	w.resetReplyStatus()
	w.uiSelection = nativeSelectionReceipt{}
	w.finishActiveIncoming()
	w.planReview = nil
	w.active = 0
	w.activeReplyTo = 0
	w.awaitingContinuation = false
	w.busy = false
	w.rootRequestID = ""
	w.activeInputKind = queuedPrompt
	w.research.root, w.research.command, w.research.roundOpen = false, false, false
}

func (w *worker) awaitTaskContinuation() { w.awaitingContinuation = true }

func (w *worker) clearAwaitingContinuation() { w.awaitingContinuation = false }

func (w *worker) controlInProgress() bool {
	return w.controlOp != controlNone || w.research.control != nil || w.goalCommand != nil
}

func (w *worker) beginControlOperation(kind controlOperation) { w.controlOp = kind }

func (w *worker) endControlOperation() {
	w.controlOp = controlNone
	w.nameStopDeadline = time.Time{}
	w.modelMenuID = 0
}

func (w *worker) sessionOperationActive() bool { return w.sessionOp != sessionOperationNone }

func (w *worker) beginSessionOperation(kind sessionOperation) { w.sessionOp = kind }

func (w *worker) endSessionOperation() { w.sessionOp = sessionOperationNone }

func (w *worker) completeSessionOperation() {
	w.endSessionOperation()
	w.compacting = false
}

func (w *worker) taskOrSessionBusy() bool {
	return w.busy || w.pendingSubmission != nil || w.sessionOperationActive() || w.externalTurn
}

func (w *worker) clearFailedHostOperation() {
	w.busy = false
	w.compacting = false
	w.endSessionOperation()
}

func (w *worker) sessionControlBusy() bool {
	return w.migrationLocked() || w.taskOrSessionBusy() || w.busyRetryID != 0 ||
		w.controlInProgress() || w.compacting || w.finishing || w.exportingSession != ""
}

func (w *worker) canDispatch() bool {
	return !w.pause.blocked() && !w.resumeFailed && !w.steerFence.active &&
		!w.sessionControlBusy() && w.ask == nil && w.askSending == 0 && len(w.queue) != 0
}

func (w *worker) canReleaseRuntime() bool {
	return !w.pause.blocked() && w.tanCount() == 0 && w.btw.active == nil && !w.migrationLocked() && w.runtime == runtimeConnected && w.client != nil &&
		!w.taskActive() && !w.taskOrSessionBusy() && w.busyRetryID == 0 && !w.controlInProgress() &&
		!w.compacting && !w.finishing && !w.previewBusy && w.autoSessionName == nil &&
		len(w.queue) == 0 && len(w.hostRequests) == 0 && w.providerUsage.pending == nil &&
		w.resumeCancel == nil && w.exportCancel == nil && w.deleteCancel == nil && w.startIntent == nil &&
		!w.hasRuntimeConfirmation()
}

func (w *worker) lifecycleIdle() bool {
	return !w.migrationLocked() && !w.binding.Running && w.runtime == runtimeReleased && w.client == nil &&
		!w.restoring && !w.runtimeResuming && !w.taskActive() &&
		!w.taskOrSessionBusy() && !w.controlInProgress() &&
		!w.compacting && !w.finishing && !w.previewBusy &&
		!w.awaitingContinuation && w.busyRetryID == 0 &&
		w.exportingSession == "" && w.ask == nil && w.askSending == 0 && len(w.deferredSteers) == 0
}

func (w *worker) canEvict() bool {
	if !w.lifecycleIdle() {
		return false
	}
	return len(w.input) == 0 && len(w.queue) == 0 && len(w.albums) == 0 && len(w.albumSuppressed) == 0 &&
		len(w.hostRequests) == 0 && w.resumeCancel == nil && w.exportCancel == nil && w.deleteCancel == nil &&
		w.bindingNameCancel == nil && w.doctorCancel == nil && w.updateResult == nil && w.startIntent == nil &&
		len(w.confirms) == 0 && w.idleProbe.cancel == nil && w.typingCancel == nil &&
		len(w.operations) == 0 && len(w.previewResult) == 0 && len(w.mediaResults) == 0 &&
		len(w.sendResults) == 0 && len(w.resumeResults) == 0 && len(w.exportResults) == 0 && len(w.deleteResults) == 0 &&
		len(w.bindingNameResults) == 0 && len(w.doctorResults) == 0 && len(w.idleProbe.results) == 0 &&
		len(w.stopCallbackReplies) == 0 &&
		len(w.albumEvents) == 0 && len(w.keyboardCleanup) == 0
}

func (w *worker) hasRuntimeConfirmation() bool {
	if w.ask != nil || w.askSending != 0 || len(w.deferredSteers) != 0 {
		return true
	}
	for _, c := range w.confirms {
		switch c.action {
		case "model", "thinking", "ui", "new", "autoresearch_clear":
			return true
		}
	}
	return false
}

func (w *worker) sessionDurable() bool {
	path := w.binding.Session
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func (w *worker) releaseIdleRuntime(now time.Time) {
	if w.statusReleaseClientID != 0 || w.b.cfg.IdleTimeout <= 0 || !w.canReleaseRuntime() || w.lastActivity.IsZero() || now.Sub(w.lastActivity) < w.b.cfg.IdleTimeout || !w.sessionDurable() {
		return
	}
	if w.plan.supported || w.plan.tracked {
		w.checkPlanState(now, true)
		return
	}
	w.releaseRuntimeWithReason(true, "idle")
}

func (w *worker) evictIfIdle(now time.Time) bool {
	if logicalWorkerIdleTimeout <= 0 || w.lastLogicalActivity.IsZero() || now.Sub(w.lastLogicalActivity) < logicalWorkerIdleTimeout {
		return false
	}
	w.exitMu.Lock()
	defer w.exitMu.Unlock()
	if w.exitRequested || !w.canEvict() {
		return false
	}
	w.exitRequested = true
	w.cancel()
	return true
}

func (w *worker) runtimeClient() (*omp.Client, bool) {
	return w.client, w.runtime == runtimeConnected && w.client != nil
}

func (w *worker) beginRuntimeStart() {
	w.sessionRuntimeActive.Store(false)
	w.sessionRuntimeStarting.Store(true)
	w.runtime = runtimeStarting
}

func (w *worker) runtimeStarted(client *omp.Client, args []string) {
	defer w.beginConsumerPhase("runtime", "runtime_started").end()
	if w.client != client {
		w.cancelDeferredSteers()
		w.endAsk(false)
		w.uiSeen = nil
		w.uiStopped = false
	}
	w.b.registerCommandMenuWorker(w)
	w.client = client
	w.launchArgs = args
	w.resetProviderUsage(args)
	w.selectedRole = confirmedModelRole{}
	w.configuredThinking = ""
	w.runtime = runtimeConnected
	w.resumeFailed = false
	w.b.sessionMu.Lock()
	w.sessionRuntimeActive.Store(true)
	w.sessionRuntimeStarting.Store(false)
	w.b.sessionMu.Unlock()
}

func (w *worker) runtimeStopped() {
	w.resetPause()
	w.resetTan()
	w.resetBtw()
	w.plan = planGuard{}
	w.rpcEventsConsumed = 0
	w.rpcLastAgentStart = 0
	w.externalAssistant = ""
	w.resetBusyRetry()
	w.externalTurn = false
	w.pendingSubmission = nil
	w.cancelGoalCommand()
	w.cancelStatusForControl()
	w.cancelHostRequests()
	w.cancelAutoSessionName()
	w.autoSessionNameFence = nil
	w.cancelDeferredSteers()
	defer w.beginConsumerPhase("runtime", "runtime_stopped").end()
	w.endAsk(false)
	w.uiSeen = nil
	w.uiStopped = false
	w.uiSelection = nativeSelectionReceipt{}
	w.cancelArgsApply(true)
	w.cancelNativeControl()
	w.cancelWorkspaceMove()
	w.resetSub2apiUsage()
	w.cancelProviderUsage()
	w.providerUsage = providerUsageState{}
	w.commitPendingReplyStatus()
	w.cancelProgressNative()
	w.invalidateResearchSettlement()
	w.selectedRole = confirmedModelRole{}
	w.configuredThinking = ""
	w.statusReleaseClientID = 0
	w.research.known, w.research.enabled = false, false
	w.clearCommandCatalog()
	for token, c := range w.confirms {
		if c.action == "ui" {
			w.dropConfirmation(token, c)
		}
	}
	w.client = nil
	w.launchArgs = nil
	w.runtime = runtimeReleased
}

func (w *worker) beginRuntimeResume() {
	w.restoring, w.runtimeResuming = true, true
}

func (w *worker) endRuntimeResume() {
	w.restoring, w.runtimeResuming = false, false
}

func (w *worker) releaseRuntimeWithReason(releaseSlot bool, reason string) {
	defer w.beginConsumerPhase("runtime", "release_runtime").end()
	w.interruptModelMenu()
	w.invalidateResearchAdmission()
	w.cancelResearchControl()
	w.stopTyping()
	w.resetIdleProbe()
	w.pendingSubmission = nil
	w.resetBusyRetry()
	w.clearAwaitingContinuation()
	// Drop old-client calls, but keep the active lane fenced until its result returns.
	for _, request := range w.rpcOperations {
		if request.finalAction != nil && w.controlOp == controlModel && (request.kind == "model_state" || request.kind == "model_roles") {
			w.endControlOperation()
		}
		w.releaseFinalAction(request.finalAction)
	}
	w.rpcOperations = nil
	sessionID := w.sessionID
	generation := w.binding.Generation
	// Disable the old client's event and Done channels before closing it, so an
	// intentional release cannot be mistaken for an unexpected exit.
	client := w.client
	w.runtimeStopped()
	if client != nil {
		clientID := client.ID()
		if w.steerFence.active || w.research.root || w.research.disablePending || w.controlOp == controlAbort {
			if err := client.TerminateNow(); err != nil {
				w.b.fail(err)
				w.cancel()
			}
		} else {
			client.Close()
		}
		if releaseSlot {
			<-w.b.slots
		}
		attrs := []slog.Attr{
			slog.String("event", "runtime_release"),
			slog.Int64("generation", generation),
			slog.String("reason", reason),
			slog.Uint64("client_id", clientID),
		}
		if validSessionID(sessionID) {
			attrs = append(attrs, slog.String("session_id", sessionID))
		}
		w.log.LogAttrs(context.Background(), slog.LevelInfo, "runtime released", attrs...)
	}
	if w.migrationRuntimeCancel != nil {
		w.migrationRuntimeCancel()
		w.migrationRuntimeCancel = nil
	}
	if w.steerFence.active {
		w.settleOutstandingSteers()
	}
	w.previewID = 0
	w.previewStopToken = ""
	w.cancelSteerProbe()
	w.sessionRuntimeStarting.Store(false)
	w.sessionRuntimeActive.Store(false)
	// A control-only restore has no live logical binding to retain the claim.
	if !w.binding.Running && !w.migrationLocked() {
		w.releaseSession()
	}
}

func (w *worker) releaseRuntime(releaseSlot bool) {
	w.releaseRuntimeWithReason(releaseSlot, "explicit")
}

func (w *worker) closeRuntime() { w.releaseRuntimeWithReason(true, "explicit") }

func (w *worker) closeFailedStart() {
	if w.runtimeResuming || w.restoring {
		w.releaseRuntimeWithReason(true, "failure")
		if w.argsResuming {
			w.releaseUncommittedContinuation()
		} else {
			w.releaseSession()
		}
		return
	}
	w.closeLogicalSession()
}

func (w *worker) ensureRuntime() (*omp.Client, error) {
	defer w.beginConsumerPhase("runtime", "ensure_runtime").end()
	// Restoring a runtime only prepares command qualification; it is not acceptance.
	action := w.finalAction
	w.finalAction = nil
	defer func() { w.finalAction = action }()
	if w.migrationLocked() {
		return nil, newMessageError(i18n.Msg.SessionMigrationUnresolvedUseMigrateRecoverRecoverExplicitly)
	}
	// A closed binding may have a temporary research-control client only.
	if !w.binding.Running {
		return nil, newMessageError(i18n.Msg.NoInstanceRunningConversationStartNewNameProjectPath)
	}
	if client, ok := w.runtimeClient(); ok {
		return client, nil
	}
	if w.runtime == runtimeStarting {
		return nil, newMessageError(i18n.Msg.OMPStartingTryAgainAfterReady)
	}
	if w.binding.Session == "" || !filepath.IsAbs(w.binding.Session) || !filepath.IsAbs(w.binding.Workspace) {
		return nil, newMessageError(i18n.Msg.NoInstanceRunningConversationStartNewNameProjectPath)
	}
	w.beginRuntimeResume()
	failure := w.start(true, w.binding.Session, w.binding.Workspace, false)
	w.endRuntimeResume()
	if client, ok := w.runtimeClient(); ok {
		w.logRuntimeEvent(slog.LevelInfo, "runtime_resume", "lazy", "runtime resumed", w.sessionID)
		return client, nil
	}
	if w.ctx.Err() == nil {
		w.logRuntimeEvent(slog.LevelWarn, "restore_runtime_failed", "lazy", "runtime restore failed", w.sessionID)
	}
	if failure != "" {
		return nil, errors.New(failure)
	}
	return nil, newMessageError(i18n.Msg.FailedResumeReleasedOMPSessionNoPromptSubmitted)
}

func (w *worker) submit(q queued) bool {
	span := w.beginConsumerPhase("store", "submit")
	span.inboxID = q.id
	defer span.end()
	if q.id == 0 {
		return true
	}
	if err := w.b.db.Submit(q.id, q.replyTo); err != nil {
		w.b.storeLog.Error("task submission persistence failed", "event", "inbox_state_write_failed")
		w.b.fail(err)
		w.cancel()
		return false
	}
	return true
}

func (w *worker) logTaskSubmit(inboxID int64) {
	attrs := []slog.Attr{
		slog.String("event", "task_submit"),
		slog.Int64("inbox_id", inboxID),
		slog.Int64("generation", w.binding.Generation),
		slog.Uint64("turn", w.turn),
	}
	if w.client != nil {
		attrs = append(attrs, slog.Uint64("client_id", w.client.ID()))
	}
	if validSessionID(w.sessionID) {
		attrs = append(attrs, slog.String("session_id", w.sessionID))
	}
	w.log.LogAttrs(context.Background(), slog.LevelInfo, "task submitted", attrs...)
}
func (w *worker) run() {
	w.touchLogicalActivity()
	w.log.Info("worker started", "event", "worker_start")
	w.initMedia()
	w.initResumePicker()
	defer func() {
		w.cancel()
		w.drainForceReplyResults()
		w.background.Wait()
		w.drainPreviewResults()
		w.drainMigrationResults()
		w.drainMediaResults()
		w.drainExportResults()
		w.drainDeleteResults()
	}()
	defer func() {
		w.teardownWorker(true)
		w.log.Info("worker stopped", "event", "worker_stop")
	}()
	if w.migration != nil {
		w.say(w.migrationStatus())
	}
	if w.startIntent != nil {
		kind := w.startIntent.Kind
		switch kind {
		case "new":
			kind = w.tr(i18n.Msg.New)
		case "resume":
			kind = w.tr(i18n.Msg.Resume)
		}
		w.say(w.tr(i18n.Msg.RequestedSessionStartInterruptedBeforeOmpIdentitySavedOutcome, kind))
	} else if w.restoring {
		w.restoreBinding()
	}
	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()
	onTick := func() bool {
		defer w.beginConsumerPhase("tick", "on_tick").end()
		now := time.Now()
		w.goalStopTimedOut(now)
		w.nameStopTimedOut(now)
		w.btwTick(now)
		w.tanTick(now)
		w.planReviewTick(now)
		w.expireStartIntent(now)
		w.typing()
		w.flushPreview()
		w.expire(now)
		w.probeStuckTask(now)
		w.maybeProbeBusyRuntime(now)
		w.steeredTick(now)
		w.researchControlTick(now)
		w.refreshProviderUsage(now)
		w.releaseIdleRuntime(now)
		return w.evictIfIdle(now)
	}
	for {
		w.finishPendingStatusRelease()
		input := w.input
		if w.autoSessionNameInputPending {
			// Preserve FIFO while the cancelled maintenance call releases its lane.
			input = nil
		}
		var events <-chan json.RawMessage
		var done <-chan struct{}
		if client, ok := w.runtimeClient(); ok && w.rpcExitPendingClientID != client.ID() {
			events = client.Events()
			done = client.Done()
		}
		// Prefer actor inputs and operation results over a continuously ready RPC event queue.
		select {
		case <-w.ctx.Done():
			return
		case request := <-w.forgetRequests:
			w.forgetBinding(request)
			continue
		case result := <-w.forgetResults:
			w.forgetFinished(result)
			continue
		case in := <-input:
			w.handle(in)
			w.dispatch()
			continue
		case <-done:
			w.failed()
			w.dispatch()
			continue
		case result := <-w.previewResult:
			w.previewFinished(result)
			w.dispatch()
			continue
		case result := <-w.nativeCatalog.results:
			w.commandCatalogFinished(result)
			w.dispatch()
			continue
		case failed := <-w.nativeHelp.done:
			w.nativeHelpFinished(failed)
			continue
		case result := <-w.migrationResults:
			w.migrationFinished(result)
			continue
		case result := <-w.operations:
			w.operationReturned(result)
			w.dispatch()
			continue
		case result := <-w.progressNative.results:
			if w.progressNativeFinished(result) {
				w.flushPreview()
			}
			continue
		case result := <-w.sub2api.results:
			w.sub2apiUsageFinished(result, time.Now())
			continue
		case result := <-w.topicRenameResults:
			w.topicRenameFinished(result)
			w.dispatch()
			continue
		case event := <-w.albumEvents:
			w.sealAlbum(event)
			w.dispatch()
			continue
		case result := <-w.mediaResults:
			w.preparedMedia(result)
			w.dispatch()
			continue
		case result := <-w.sendResults:
			w.preparedSend(result)
			w.dispatch()
			continue
		case result := <-w.resumeResults:
			w.resumeListed(result)
			w.dispatch()
			continue
		case result := <-w.exportResults:
			w.exportFinished(result)
			w.dispatch()
			continue
		case result := <-w.deleteResults:
			w.sessionDeleteFinished(result)
			w.dispatch()
			continue
		case result := <-w.bindingNameResults:
			w.bindingNamesLoaded(result)
			w.dispatch()
			continue
		case result := <-w.pause.results:
			w.pauseFinished(result)
			w.dispatch()
			continue
		case result := <-w.tan.results:
			w.tanFinished(result)
			w.dispatch()
			continue
		case result := <-w.btw.result:
			w.btwFinished(result)
			continue
		case result := <-w.btw.preview:
			w.btwPreviewFinished(result)
			continue
		case latest := <-w.updateResult:
			w.finishUpdateCheck(latest)
			continue
		case result := <-w.doctorResults:
			w.doctorFinished(result)
			w.dispatch()
			continue
		case result := <-w.idleProbe.results:
			w.idleProbeFinished(result, time.Now())
			w.dispatch()
			continue
		case <-tick.C:
			if onTick() {
				return
			}
			w.dispatch()
			continue
		default:
		}
		if events != nil {
			select {
			case raw, ok := <-events:
				if !ok {
					w.failed()
				} else {
					w.ingestEvent(raw)
				}
				w.dispatch()
				continue
			default:
			}
		}
		select {
		case <-w.ctx.Done():
			return
		case request := <-w.forgetRequests:
			w.forgetBinding(request)
		case result := <-w.forgetResults:
			w.forgetFinished(result)
		case in := <-input:
			w.handle(in)
		case raw, ok := <-events:
			if !ok {
				w.failed()
				continue
			}
			w.ingestEvent(raw)
		case <-done:
			w.failed()
		case result := <-w.previewResult:
			w.previewFinished(result)
		case result := <-w.nativeCatalog.results:
			w.commandCatalogFinished(result)
		case failed := <-w.nativeHelp.done:
			w.nativeHelpFinished(failed)
		case result := <-w.operations:
			w.operationReturned(result)
		case result := <-w.topicRenameResults:
			w.topicRenameFinished(result)
		case event := <-w.albumEvents:
			w.sealAlbum(event)
		case result := <-w.mediaResults:
			w.preparedMedia(result)
		case result := <-w.sendResults:
			w.preparedSend(result)
		case result := <-w.resumeResults:
			w.resumeListed(result)
		case result := <-w.exportResults:
			w.exportFinished(result)
		case result := <-w.deleteResults:
			w.sessionDeleteFinished(result)
		case result := <-w.migrationResults:
			w.migrationFinished(result)
		case result := <-w.bindingNameResults:
			w.bindingNamesLoaded(result)
		case result := <-w.pause.results:
			w.pauseFinished(result)
		case result := <-w.tan.results:
			w.tanFinished(result)
		case result := <-w.btw.result:
			w.btwFinished(result)
		case result := <-w.btw.preview:
			w.btwPreviewFinished(result)
		case latest := <-w.updateResult:
			w.finishUpdateCheck(latest)
		case result := <-w.doctorResults:
			w.doctorFinished(result)
		case result := <-w.idleProbe.results:
			w.idleProbeFinished(result, time.Now())
		case result := <-w.steerFence.probeResults:
			w.steeredQuiescenceFinished(result)
		case result := <-w.progressNative.results:
			if w.progressNativeFinished(result) {
				w.flushPreview()
			}
		case result := <-w.sub2api.results:
			w.sub2apiUsageFinished(result, time.Now())
		case <-tick.C:
			if onTick() {
				return
			}
		}
		w.dispatch()
	}
}

func (w *worker) operationFinished(result operationResult) {
	if result.kind == "busy_state" {
		w.busyProbeFinished(result)
		return
	}
	if result.kind == "auto_session_name" {
		w.autoSessionNameFinished(result)
		return
	}
	if result.kind == "name" {
		if operation, ok := result.meta.(*sessionNameOperation); ok && operation != nil && operation.barrierConfirmed && w.autoSessionNameFence == operation.fence {
			w.autoSessionNameFence = nil
		}
	}
	if result.kind == "reply_usage" {
		w.replyUsageFinished(result)
		return
	}
	if result.kind == "args_state" {
		w.argsStateFinished(result)
		return
	}
	if result.kind == "native_control" {
		w.nativeControlFinished(result)
		return
	}
	if result.kind == "workspace_move" {
		w.workspaceMoveFinished(result)
		return
	}
	if result.kind == "research_control" {
		w.researchControlFinished(result)
		if w.research.control == nil && w.client != nil {
			w.resolveSlashInputs()
		}
		return
	}
	if result.kind == "research_admission" {
		w.researchAdmissionFinished(result)
		return
	}
	if result.kind == "research_settlement" {
		w.researchSettlementFinished(result)
		return
	}
	if result.kind == "goal_state" || result.kind == "goal_drop" || result.kind == "goal_control" {
		w.goalCommandFinished(result)
		return
	}
	pendingActive := w.pendingSubmission != nil && result.active == w.pendingSubmission.q.id
	if result.generation != w.binding.Generation || result.active != 0 && result.active != w.active && !pendingActive || result.turn != 0 && result.turn != w.turn {
		return
	}
	if result.clientID != 0 && (w.client == nil || w.client.ID() != result.clientID) {
		return
	}
	if result.err != nil && w.log.Enabled(context.Background(), slog.LevelDebug) {
		attrs := []slog.Attr{
			slog.String("event", "request_failed"),
			slog.String("phase", "handled"),
			slog.Uint64("client_id", result.clientID),
			slog.Int64("generation", result.generation),
			slog.Uint64("turn", result.turn),
			slog.String("error_kind", omp.ClassifyError(result.err)),
		}
		if result.active != 0 {
			attrs = append(attrs, slog.Int64("inbox_id", result.active))
		}
		w.log.LogAttrs(context.Background(), slog.LevelDebug, "rpc request failed", attrs...)
	}
	if result.kind == "steer" {
		w.steerOperationFinished(result)
		w.probeResearchSettlement()
		return
	}
	if result.kind == "prompt" || result.kind == "native_prompt" {
		w.finishPromptSubmission(result)
		return
	}
	if strings.HasPrefix(result.kind, "model_") {
		w.modelOperationFinished(result)
		return
	}
	switch result.kind {
	case "idle_plan":
		w.idlePlanFinished(result)
	case "plan_review_state":
		w.planReviewStateFinished(result)
	case "goal_start":
		w.goalStarted(result)
	case "goal_pause":
		w.goalPaused(result)
	case "handoff":
		w.completeSessionOperation()
		cancelled := result.cancelled
		uncertain := uncertainOperationOutcome(result.err, cancelled)
		if result.err == nil && !cancelled {
			var response *struct {
				SavedPath string `json:"savedPath"`
			}
			if err := json.Unmarshal(result.data, &response); err != nil {
				uncertain = true
			} else {
				local, _ := result.meta.(bool)
				if local && response == nil {
					w.say(w.tr(i18n.Msg.HandoffLocalEmpty))
					return
				}
				cancelled = response == nil
				uncertain = cancelled || local && response.SavedPath == ""
			}
		}
		if uncertain {
			w.releaseRuntimeWithReason(true, "failure")
		}
		if result.err != nil {
			if uncertain {
				w.say(w.tr(i18n.Msg.HandoffFailedOutcomeUncertainInstanceClosedWillResumeOn))
			} else {
				w.say(w.tr(i18n.Msg.OmpRejectedHandoff))
			}
		} else if cancelled {
			w.say(w.tr(i18n.Msg.HandoffCanceledWithoutResultInstanceClosedWillResumeOn))
		} else if uncertain {
			w.say(w.tr(i18n.Msg.HandoffResultCouldNotConfirmedInstanceClosedWillResume))
		} else {
			w.touchBinding()
			w.say(w.tr(i18n.Msg.HandoffCompleted))
		}
	case "compact", "":
		w.completeSessionOperation()
		uncertain := uncertainOperationOutcome(result.err, result.cancelled)
		if uncertain {
			w.releaseRuntimeWithReason(true, "failure")
		}
		var message string
		if result.err != nil {
			if uncertain {
				message = w.tr(i18n.Msg.CompactionFailedOutcomeUncertainInstanceClosedWillResumeOn)
			} else {
				message = w.tr(i18n.Msg.OmpRejectedCompaction)
			}
		} else if result.cancelled {
			message = w.tr(i18n.Msg.CompactionCanceledInstanceClosedWillResumeOnNextRequest)
		} else {
			w.touchBinding()
			var state statusState
			if json.Unmarshal(result.data, &state) != nil {
				state = statusState{}
			}
			if state.SessionID != w.sessionID {
				if state.SessionID != "" {
					// Resume the saved binding before another request can use this runtime.
					w.releaseRuntimeWithReason(true, "failure")
				}
				state = statusState{}
			}
			message = w.tr(i18n.Msg.CompactionCompletedContext, state.contextText(w.b.language()))
		}
		messageID, _ := result.meta.(int64)
		w.finishMenuOrSay(messageID, message)
	case "abort":
		if w.steerFence.goal != nil && (result.err != nil || result.cancelled) {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
			return
		}
		if result.err != nil || result.cancelled {
			// Stop already revoked inputs; a rejected abort cannot leave them waiting.
			revokedHostRequests, _ := result.meta.(bool)
			if w.ask != nil || revokedHostRequests || uncertainOperationOutcome(result.err, result.cancelled) {
				w.releaseRuntimeWithReason(true, "failure")
				if w.active != 0 {
					w.finishUncertain(w.tr(i18n.Msg.AbortOutcomeUncertainActiveTaskWillNotReplayedAutomatically))
				}
			}
			w.endControlOperation()
			w.uiStopped = false
			w.say(w.tr(i18n.Msg.AbortRequestFailed))
		} else {
			if w.steerFence.goal != nil {
				w.goalStopAcknowledged(result)
				return
			}
			w.completeAbort(true, result.message)
		}
	case "abort_state":
		idle, settled, pending := rpcIdleState(result.data)
		for _, c := range w.confirms {
			if c.action == "ui" {
				pending = true
				break
			}
		}
		pending = pending || w.ask != nil || w.askSending != 0 || len(w.hostRequests) != 0 || w.client.BufferedOutput()
		revokedHostRequests, _ := result.meta.(bool)
		if result.err == nil && !result.cancelled && idle && settled && !pending && !revokedHostRequests && !w.taskActive() && !w.taskOrSessionBusy() && !w.compacting {
			w.completeAbort(false, w.tr(i18n.Msg.NoActiveTaskQueuedPromptsCleared))
		} else {
			client := w.client
			w.startOperation("abort", client, func(ctx context.Context) (json.RawMessage, error) {
				return client.Call(ctx, "abort", nil)
			}, 0, result.message, revokedHostRequests)
		}
	case "status":
		if w.controlOp != controlStatus {
			return
		}
		w.statusCancel = nil
		w.endControlOperation()
		var state detailedStatusState
		valid := result.err == nil && !result.cancelled && json.Unmarshal(result.data, &state) == nil
		mode, _ := result.meta.(*statusModeResult)
		if mode != nil && mode.sessionID != "" {
			catalog := w.client.CommandCatalog()
			if mode.epoch == catalog.Epoch && mode.sessionID == catalog.SessionID {
				w.research.known = mode.known
				if mode.known {
					w.research.enabled = mode.enabled
				}
			}
		}
		if !valid {
			w.releaseStatusRuntime(result, false)
			w.say(w.tr(i18n.Msg.FailedReadSessionState))
			return
		}
		if state.SessionID == w.binding.SessionID {
			state.ConfiguredThinking = w.configuredThinking
			if state.PlanModeEnabled.Present {
				w.plan.supported = true
			}
			if state.PlanModeEnabled.Value != nil && !w.taskActive() {
				w.trackPlan(*state.PlanModeEnabled.Value)
			}
		}
		// A temporary /status process also needs positive evidence that Plan is off.
		if w.plan.supported && (state.SessionID != w.binding.SessionID || state.PlanModeEnabled.Value == nil || *state.PlanModeEnabled.Value) {
			w.statusReleaseClientID = 0
		}
		if mode != nil && mode.view == statusContext {
			if state.SessionID == "" || state.SessionID != mode.boundSession || state.SessionID != w.binding.SessionID {
				w.statusReleaseClientID = 0
				w.say(w.tr(i18n.Msg.FailedReadSessionState))
				return
			}
			w.releaseStatusRuntime(result, true)
			w.say(formatContextBreakdown(w.b.language(), mode.breakdown, state.statusState))
			return
		}
		research := w.researchStatus()
		w.releaseStatusRuntime(result, true)
		home, _ := os.UserHomeDir()
		text := formatRuntimeStatus(w.b.language(), state, w.binding.Workspace, w.sessionID, home, len(w.queue), time.Since(w.lastActivity), w.runtime == runtimeConnected)
		if w.pause.unknown {
			text += "\n" + w.tr(i18n.Pause.Unconfirmed)
		} else if w.pause.active() {
			text += "\n" + w.tr(i18n.Pause.Duration, time.Since(w.pause.since).Truncate(time.Second).String())
		}
		count := w.tanCount()
		if count != 0 {
			text += "\n" + w.tr(i18n.Msg.BackgroundTans, count)
		}
		w.say(text + w.statusArgsPreset() + research)
	case "name":
		w.nameStopDeadline = time.Time{}
		if w.controlOp == controlName {
			w.endControlOperation()
		}
		if result.err != nil {
			w.say(w.tr(i18n.Msg.SessionNameChangeCouldNotConfirmedUseStatusCheck))
			return
		}
		w.touchBinding()
		w.say(result.message)
	default:
		w.endControlOperation()
	}
}

// teardownWorker releases runtime/session resources and settles unconfirmed work.
// Callers reusing the worker must clear its task fields separately.
func (w *worker) teardownWorker(releaseSlot bool) {
	defer w.beginConsumerPhase("runtime", "teardown_worker").end()
	if w.autoSessionNameInputPending {
		w.mark(w.autoSessionNameInput.id, store.InboxCancelled)
		w.autoSessionNameInput = incoming{}
		w.autoSessionNameInputPending = false
	}
	if w.migrationRun != nil {
		w.cancelMigration("shutdown", false)
	}
	w.flushReplyStatus()
	w.invalidateResearchSettlement()
	w.rotatePreview(0)
	var interruptedReplies []string
	if w.taskActive() && w.assistantDelivery.body {
		interruptedReplies = w.remainingAssistantReplies(w.tr(i18n.Msg.OmpExitedTaskOutcomeUncertainWillNotReplayedAutomatically))
	}
	w.interruptModelMenu()
	w.b.removeCommandMenu(w)
	completion := w.taskCompletionAttrs(w.active, "uncertain")
	w.stopTyping()
	w.resetIdleProbe()
	w.cancelResumeList()
	w.forgetConfirmation = nil
	if w.deleteCancel != nil {
		w.deleteCancel()
	}
	w.cancelBindingNameLookup()
	if w.doctorCancel != nil {
		w.doctorCancel()
		w.doctorCancel = nil
	}

	w.clearQueue()
	w.clearAlbums()
	w.pendingSubmission = nil
	w.externalTurn = false
	w.externalAssistant = ""
	w.resetBusyRetry()
	w.cancelHostRequests()
	w.progress = progressState{}
	w.progressSuppressed = false
	w.turn++
	w.finishing = false
	w.compacting = false
	w.endSessionOperation()
	w.endControlOperation()
	w.activeReplyTo = 0
	w.stream.Reset()
	w.resetAssistantResult()
	w.clearConfirmations()
	w.releaseRuntime(releaseSlot)
	w.releaseSession()
	if activeID := w.active; activeID != 0 {
		// A killed shutdown must leave either a submitted task or a durable
		// interruption marker, never an uncertain task with no warning.
		interrupted := w.binding.Running && w.ctx.Err() != nil
		commitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var err error
		if interrupted {
			err = w.b.db.InterruptTask(commitCtx, w.binding, activeID, interruptedReplies)
		} else {
			err = w.b.db.CompleteInboxUncertainWithReplies(commitCtx, activeID, w.key.chat, w.key.thread, interruptedReplies)
		}
		cancel()
		if err != nil {
			w.b.storeLog.Error("incomplete result commit failed", "event", "final_commit_failed")
			w.b.fail(err)
		} else {
			if interrupted {
				w.binding.Interrupted = true
			}
			w.log.LogAttrs(context.Background(), slog.LevelInfo, "task completed", completion...)
		}
	}
	w.finishActiveIncoming()
	w.clearSteerFence()
	w.research = autoresearchState{}
}

func (w *worker) closeLogicalSession() bool {
	if w.workspaceMove != nil {
		w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
		return false
	}
	if !w.consumeFinalAction() {
		return false
	}
	w.cancelFollowupInputs()
	w.cancelArgsApply(true)
	if w.migrationLocked() {
		w.cancelMigration("closed", false)
		return true
	}
	if !w.cancelStart() || !w.persistClosed() {
		return false
	}
	sessionID := w.sessionID
	generation := w.binding.Generation
	clientID := uint64(0)
	if w.client != nil {
		clientID = w.client.ID()
	}
	w.clearQueue()
	w.teardownWorker(true)
	w.clearTask()
	attrs := []slog.Attr{
		slog.String("event", "session_close"),
		slog.Int64("generation", generation),
		slog.String("reason", "explicit"),
	}
	if validSessionID(sessionID) {
		attrs = append(attrs, slog.String("session_id", sessionID))
	}
	if clientID != 0 {
		attrs = append(attrs, slog.Uint64("client_id", clientID))
	}
	w.log.LogAttrs(context.Background(), slog.LevelInfo, "session closed", attrs...)
	return true
}

func (w *worker) failed() {
	defer w.beginConsumerPhase("runtime", "failed").end()
	if w.migrationLocked() {
		w.cancelMigration("runtime_exit", true)
		return
	}
	goal := w.steerFence.goal
	if !w.managedRun() {
		w.flushReplyStatus()
	}
	if w.ctx.Err() != nil {
		return
	}
	if w.runtime == runtimeReleased && w.client == nil {
		return
	}
	clientID := uint64(0)
	if w.client != nil {
		clientID = w.client.ID()
	}
	if clientID != 0 && w.rpcOperationActive && w.rpcOperationClientID == clientID {
		if w.rpcExitPendingClientID != clientID {
			w.rpcExitPendingClientID = clientID
			w.logRuntimeEvent(slog.LevelWarn, "runtime_exit", "failure", "runtime exited", w.sessionID)
		}
		return
	}
	if clientID != 0 && w.rpcExitPendingClientID != clientID {
		w.logRuntimeEvent(slog.LevelWarn, "runtime_exit", "failure", "runtime exited", w.sessionID)
	}
	w.rpcExitPendingClientID = 0
	if w.research.root {
		w.retireResearch(w.tr(i18n.Msg.OmpExitedDuringAutoresearchTaskOutcomeUncertainWillNot))
		return
	}
	if w.managedRun() && w.replyStatus.pending != nil {
		// Teardown commits the confirmed reply without clearing the queue.
		w.releaseRuntimeWithReason(true, "failure")
		w.endControlOperation()
		w.completeSessionOperation()
		return
	}
	if goal != nil {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	if w.steerFence.active {
		w.retireTaskRuntime(w.tr(i18n.Msg.OmpExitedWhileSteeringTaskOutcomeUncertainWillNot))
		return
	}
	w.clearQueue()
	w.retireTaskRuntime(w.tr(i18n.Msg.OmpExitedTaskOutcomeUncertainWillNotReplayedAutomatically))
}
func (w *worker) cancelQueuedTask(id int64) bool {
	for i := range w.queue {
		if w.queue[i].id != id {
			continue
		}
		q := w.queue[i]
		if q.busyRetries != 0 {
			w.cancelDeferredSteers()
		}
		if w.busyRetryID == id {
			w.resetBusyRetry()
		}
		if probe := w.research.admission; probe != nil && probe.inbox == id {
			w.invalidateResearchAdmission()
		}
		if c := w.research.control; c != nil && c.intent == "route" && c.queued && c.inbox == id {
			w.endResearchControl(c)
		}
		if q.album {
			if q.preparing && q.cancel == nil {
				count := 1
				if album, ok := w.albums[q.albumKey]; ok {
					count = len(album.messages)
				}
				w.log.Info("album preparation finished", "event", "album_prepare", "inbox_id", q.id, "count", count, "result", "cancelled")
			}
			w.suppressAlbum(q.albumKey)
			w.cancelAlbum(q.id)
		}
		if q.cancel != nil {
			q.cancel()
		}
		w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
		w.queue = append(w.queue[:i], w.queue[i+1:]...)
		if w.mark(q.id, "cancelled") {
			w.releaseFinalAction(q.finalAction)
			w.logQueuedTaskComplete(q.id, "cancelled")
		}
		return true
	}
	return false
}

func (w *worker) clearQueue() {
	for len(w.queue) > 0 {
		w.cancelQueuedTask(w.queue[0].id)
	}
}

func (w *worker) prepareStop() {
	if w.pendingSubmission != nil {
		w.pendingSubmission.stopRequested = true
	}
	if w.goalCommand != nil && !w.goalCommand.mutating() {
		w.cancelGoalCommand()
	}
	w.cancelDeferredSteers()
	w.pauseAsk()
	w.cancelFollowupInputs()
	w.cancelArgsApply(true)
}

func (w *worker) stop() {
	if !w.consumeFinalAction() {
		return
	}
	w.prepareStop()
	if w.tanCount() > 0 {
		w.stopTans()
		if !w.taskOrSessionBusy() && w.research.control == nil && w.research.admission == nil && w.nativeControl == nil && w.workspaceMove == nil && !w.migrationLocked() {
			w.clearQueue()
			return
		}
	}
	if w.migrationLocked() {
		w.cancelMigration("cancelled", true)
		return
	}
	if request := w.workspaceMove; request != nil {
		w.clearQueue()
		if request.phase == "catalog" {
			w.cancelWorkspaceMove()
			w.say(w.tr(i18n.Msg.AbortRequestedQueuedPromptsCleared))
		} else {
			w.say(w.tr(i18n.Msg.WorkspaceMoveAlreadySubmittedCannotStop))
		}
		return
	}
	if w.nativeControl != nil {
		w.clearQueue()
		w.stopNativeControl(w.tr(i18n.Msg.AbortRequestedQueuedPromptsCleared))
		return
	}
	if w.research.control != nil {
		w.handleResearchStop()
		w.clearQueue()
		return
	}
	// A pending lookup cannot prove mode is off. Stop it on a fresh runtime
	// rather than starting another blocking lookup behind the canceled one.
	pendingMode := w.research.admission != nil && !w.research.admission.ready && w.researchAvailable(w.research.admission.client)
	w.clearQueue()
	if pendingMode {
		w.retireResearch(w.tr(i18n.Msg.AutoresearchAdmissionInterruptedTaskOutcomeUncertainWillNotReplayed))
		w.disableResearch(0)
		return
	}
	if w.steerFence.goal != nil || w.loopRunning() {
		w.requestAbort(w.tr(i18n.Msg.AbortRequestedQueuedPromptsCleared))
		return
	}
	if w.handleResearchStop() {
		return
	}
	if w.steerFence.active && w.steerFence.run == nil {
		w.stopSteeredRoot()
		return
	}
	w.requestAbort(w.tr(i18n.Msg.AbortRequestedQueuedPromptsCleared))
}

func (w *worker) stopActiveTask() {
	w.prepareStop()
	if w.nativeControl != nil {
		w.stopNativeControl(w.tr(i18n.Msg.AbortRequestedCurrentTaskQueuedPromptsWillContinue))
		return
	}
	if w.steerFence.goal != nil || w.loopRunning() {
		w.requestAbort(w.tr(i18n.Msg.AbortRequestedCurrentTaskQueuedPromptsWillContinue))
		return
	}
	if w.handleResearchStop() {
		return
	}
	if w.steerFence.active && w.steerFence.run == nil {
		w.stopSteeredRoot()
		return
	}
	w.requestAbort(w.tr(i18n.Msg.AbortRequestedCurrentTaskQueuedPromptsWillContinue))
}

// A naming RPC can hold the mutation lane. Bound the wait for Stop even
// when there is no Goal owner with its own ACK cutoff and deadline.
func (w *worker) nameStopTimedOut(now time.Time) {
	if !w.nameStopDeadline.IsZero() && !now.Before(w.nameStopDeadline) {
		w.retireTaskRuntime(w.tr(i18n.Msg.AbortOutcomeUncertainActiveTaskWillNotReplayedAutomatically))
	}
}

func (w *worker) requestAbort(notice string) {
	if w.runtime == runtimeReleased {
		w.say(w.tr(i18n.Msg.NoActiveTaskQueuedPromptsCleared))
		return
	}
	// A queued status read or abort cannot overtake a prompt blocked on UI.
	p := w.pendingSubmission
	if p != nil && p.uiObserved {
		w.beginControlOperation(controlAbort)
		w.retireTaskRuntime(w.tr(i18n.Msg.AbortOutcomeUncertainActiveTaskWillNotReplayedAutomatically))
		return
	}
	goal := w.steerFence.goal
	// Let a submitted name change finish on its lane without losing Stop.
	if w.controlInProgress() && !w.stopCanWaitForName() {
		w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
		return
	}
	client, connected := w.runtimeClient()
	if !connected {
		w.say(w.tr(i18n.Msg.AbortRequestFailed))
		return
	}
	if goal == nil && w.controlOp == controlName {
		w.nameStopDeadline = time.Now().Add(idleProbeTimeout)
	}
	revokedHostRequests := len(w.hostRequests) != 0
	w.cancelPendingHostRequests()
	w.beginControlOperation(controlAbort)
	if !w.taskActive() {
		w.startOperation("abort_state", client, func(ctx context.Context) (json.RawMessage, error) {
			probeCtx, cancel := context.WithTimeout(ctx, idleProbeTimeout)
			defer cancel()
			return client.Call(probeCtx, "get_state", nil)
		}, 0, notice, revokedHostRequests)
		return
	}
	if goal != nil {
		cutoff := new(omp.EventCutoff)
		deadline := time.Now().Add(idleProbeTimeout)
		goal.stopCutoff, goal.stopDeadline = cutoff, deadline
		w.startOrderedOperation("abort", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
			ctx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			return client.CallWithEventCutoff(ctx, "abort_and_restore_queue", nil, cutoff)
		}, 0, notice, revokedHostRequests)
		return
	}
	w.startOperation("abort", client, func(ctx context.Context) (json.RawMessage, error) {
		return client.Call(ctx, "abort", nil)
	}, 0, notice, revokedHostRequests)
}

func (w *worker) completeAbort(retire bool, notice string) {
	goal := w.steerFence.goal
	completed := goal != nil && goal.completedAt != 0 && goal.runEnded && w.steerFence.terminal == terminalDone
	failed := goal != nil && goal.runEnded && w.steerFence.terminal == terminalUncertain
	failureNotice := w.steerFence.notice
	if retire {
		// Abort acknowledgements do not fence native asynchronous continuations.
		w.releaseRuntimeWithReason(true, "explicit")
		w.completeSessionOperation()
	}
	w.endControlOperation()
	w.uiStopped = false
	if retire {
		w.askCancelReceipt = false
		if w.taskActive() {
			if completed && w.hasAssistantBody() {
				w.finishReplyWithStatus(false)
				w.say(notice)
				return
			}
			if failed {
				if !w.finishUncertain(failureNotice) {
					return
				}
			} else if !w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion)) {
				return
			}
		} else {
			w.cancelHostRequests()
			w.clearTaskConfirmations()
		}
	}
	w.touchBinding()
	w.say(notice)
}

func (w *worker) startOperation(kind string, client *omp.Client, call func(context.Context) (json.RawMessage, error), active int64, message string, metadata ...any) {
	w.enqueueRPCOperation(kind, client, rpcOperation{call: call}, active, message, metadata...)
}

func (w *worker) startOrderedOperation(kind string, client *omp.Client, call func(context.Context) (json.RawMessage, uint64, error), active int64, message string, metadata ...any) {
	w.enqueueRPCOperation(kind, client, rpcOperation{orderedCall: call}, active, message, metadata...)
}

func (w *worker) enqueueRPCOperation(kind string, client *omp.Client, request rpcOperation, active int64, message string, metadata ...any) {
	readOnly := kind == "model_state" || kind == "model_roles" || kind == "args_state" || kind == "goal_state" || kind == "busy_state" || kind == "idle_plan" || kind == "plan_review_state"
	var operationMeta any
	if len(metadata) != 0 {
		operationMeta = metadata[0]
	}
	if c, ok := operationMeta.(*nativeControlRequest); ok && c.phase == "catalog" {
		readOnly = true
	}
	if c, ok := operationMeta.(*workspaceMoveRequest); ok && c.phase == "catalog" {
		readOnly = true
	}
	if c, ok := operationMeta.(*researchControl); ok && c.phase != "prompt" {
		readOnly = true
	}
	if readOnly {
		w.holdFinalAction()
	} else if !w.consumeFinalAction() {
		if strings.HasPrefix(kind, "model_set_") {
			w.endControlOperation()
		}
		return
	}
	w.statusReleaseClientID = 0
	if kind == "steer" {
		w.invalidateResearchSettlement()
	}
	request.generation = w.binding.Generation
	request.active = active
	request.turn = w.turn
	request.clientID = client.ID()
	request.kind = kind
	request.message = message
	request.finalAction = w.finalAction
	if len(metadata) > 0 {
		request.meta = metadata[0]
	}
	if kind == "reply_usage" || kind == "idle_plan" {
		// Metadata refresh must not keep an otherwise idle runtime alive.
		w.resetIdleProbe()
	} else {
		w.touchActivity()
	}
	w.rpcOperations = append(w.rpcOperations, request)
	w.dispatchRPCOperation()
}

func (w *worker) dispatchRPCOperation() {
	if w.rpcOperationActive || w.rpcExitPendingClientID != 0 || len(w.rpcOperations) == 0 || w.ctx.Err() != nil {
		return
	}
	request := w.rpcOperations[0]
	w.rpcOperations[0] = rpcOperation{}
	w.rpcOperations = w.rpcOperations[1:]
	if len(w.rpcOperations) == 0 {
		w.rpcOperations = nil
	}
	w.rpcOperationActive = true
	w.rpcOperationClientID = request.clientID
	// A native dialog may block admission. Stop the short timer on the first
	// such request, but keep the original absolute upper bound and parent.
	const ordinaryTimeout = 30 * time.Second
	ctx := w.ctx
	var cancel context.CancelFunc
	pending := w.pendingSubmission
	if (request.kind == "prompt" || request.kind == "native_prompt") && pending != nil && pending.q.id == request.active {
		var limitCancel context.CancelFunc
		ctx, limitCancel = context.WithTimeout(ctx, 10*time.Minute)
		var ackCancel context.CancelCauseFunc
		ctx, ackCancel = context.WithCancelCause(ctx)
		timer := time.AfterFunc(ordinaryTimeout, func() { ackCancel(context.DeadlineExceeded) })
		pending.ackTimer = timer
		cancel = func() {
			timer.Stop()
			ackCancel(nil)
			limitCancel()
		}
	} else if request.kind != "research_settlement" {
		// Research settlement owns cancellation and separate native/Git deadlines.
		timeout := ordinaryTimeout
		if request.kind == "compact" || request.kind == "handoff" {
			timeout = 180 * time.Second
		}
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		if cancel != nil {
			defer cancel()
		}
		var data json.RawMessage
		var events uint64
		var err error
		if request.orderedCall != nil {
			data, events, err = request.orderedCall(ctx)
		} else {
			data, err = request.call(ctx)
		}
		if errors.Is(err, context.Canceled) && context.Cause(ctx) == context.DeadlineExceeded {
			err = context.DeadlineExceeded
		}
		result := operationResult{
			generation:  request.generation,
			active:      request.active,
			turn:        request.turn,
			clientID:    request.clientID,
			events:      events,
			kind:        request.kind,
			data:        data,
			message:     request.message,
			meta:        request.meta,
			finalAction: request.finalAction,
			err:         err,
		}
		select {
		case w.operations <- result:
		case <-w.ctx.Done():
		}
	}()
}

func (w *worker) operationReturned(result operationResult) {
	defer w.beginConsumerPhase("operation", "operation_returned").end()
	defer w.withFinalAction(result.finalAction)()
	if result.kind == "auto_session_name_state" {
		w.autoSessionNameChecked(result)
		return
	}
	if w.askOperationFinished(result) {
		return
	}
	if w.followupPromptFinished(result) {
		return
	}
	if result.kind == "reply_status" {
		w.replyStatusFinished(result)
		return
	}
	w.rpcOperationActive = false
	w.rpcOperationClientID = 0
	pendingExit := result.clientID != 0 && w.rpcExitPendingClientID == result.clientID
	w.operationFinished(result)
	if result.kind == "reply_usage" && w.client != nil && w.client.ID() == result.clientID && w.client.Stopping() {
		w.releaseRuntimeWithReason(true, "usage_unconfirmed")
		w.rpcExitPendingClientID = 0
		pendingExit = false
	}
	if pendingExit {
		if client, connected := w.runtimeClient(); connected && client.ID() == result.clientID {
			w.failed()
		} else {
			w.rpcExitPendingClientID = 0
		}
	}
	if result.kind == "auto_session_name" {
		w.resumeAutoSessionNameInput()
	}
	w.dispatchRPCOperation()
}

// Both the reader and this actor count only delivered Events, not responses.
// Every counted frame is already queued by the reader, so this never waits for
// subsequent native activity. A closed stream means the prefix cannot be proved.
func (w *worker) consumeRPCPrefix(client *omp.Client, through uint64) bool {
	for w.client == client && w.rpcEventsConsumed < through {
		select {
		case raw, open := <-client.Events():
			if !open {
				return false
			}
			w.event(raw)
		case <-w.ctx.Done():
			return false
		}
	}
	return w.client == client
}

func (w *worker) beginControl(kind string, call func(*omp.Client, context.Context) (json.RawMessage, error), message string, metadata ...any) bool {
	if w.controlInProgress() {
		w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
		return false
	}
	client, err := w.ensureRuntime()
	if err != nil {
		w.say(w.errorText(err))
		return false
	}
	if !w.consumeFinalAction() {
		return false
	}
	switch kind {
	case "status":
		w.beginControlOperation(controlStatus)
	case "name":
		w.beginControlOperation(controlName)
	}
	w.startOperation(kind, client, func(ctx context.Context) (json.RawMessage, error) {
		return call(client, ctx)
	}, 0, message, metadata...)
	return true
}

func (w *worker) call(kind string, fields map[string]any) (json.RawMessage, error) {
	client, err := w.ensureRuntime()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	defer cancel()
	raw, err := client.Call(ctx, kind, fields)
	if err != nil {
		// Invalidate watchdog evidence without extending the runtime idle lifetime.
		w.resetIdleProbe()
		if w.log.Enabled(context.Background(), slog.LevelDebug) {
			attrs := []slog.Attr{
				slog.String("event", "request_failed"),
				slog.String("phase", "handled"),
				slog.Uint64("client_id", client.ID()),
				slog.Int64("generation", w.binding.Generation),
				slog.Uint64("turn", w.turn),
				slog.String("error_kind", omp.ClassifyError(err)),
			}
			if w.active != 0 {
				attrs = append(attrs, slog.Int64("inbox_id", w.active))
			}
			w.log.LogAttrs(context.Background(), slog.LevelDebug, "rpc request failed", attrs...)
		}
		return raw, err
	}
	w.touchActivity()
	return raw, nil
}

func (w *worker) newWorkspace(arg string) (string, error) {
	if arg != "" {
		return resolveWorkspace(w.b.cfg.WorkspaceRoot, arg)
	}
	old, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if errors.Is(err, sql.ErrNoRows) || err == nil && old.Workspace == "" {
		return resolveWorkspace(w.b.cfg.WorkspaceRoot, w.b.cfg.WorkspaceRoot)
	}
	if err != nil {
		return "", newMessageError(i18n.Msg.FailedReadSessionBinding)
	}
	if !filepath.IsAbs(old.Workspace) {
		return "", newMessageError(i18n.Msg.CannotDetermineWorkingDirectoryUseNewNameProjectPath)
	}
	return old.Workspace, nil
}

func (w *worker) start(resume bool, target, expectedCWD string, replace bool) string {
	return w.reportStartFailure(w.startInternal(resume, target, expectedCWD, replace, 0, false, 0))
}

func (w *worker) startFencedWithArgs(resume bool, target, expectedCWD string, replace bool, generation int64, epoch uint64, args argsLaunch) {
	w.reportStartFailure(w.startInternalWithArgs(resume, target, expectedCWD, replace, generation, true, epoch, &args))
}

func (w *worker) reportStartFailure(message string) string {
	if message != "" && !w.runtimeResuming {
		w.say(message)
	}
	return message
}

func (w *worker) renameNewTopic(workspace string) {
	if w.key.thread == 0 || w.b.tg == nil || w.topicRenamePending {
		return
	}
	name := clipUTF16(menuText(filepath.Base(filepath.Clean(workspace)), 128), 128)
	if name == "" {
		return
	}
	reservation, err := w.b.db.ReserveTopicName(w.b.bot.ID, w.key.chat, w.key.thread, name)
	if errors.Is(err, store.ErrTopicNameExplicit) {
		return
	}
	if err != nil {
		w.b.storeLog.Error("topic name reservation failed", "event", "topic_name_write_failed", "reason", "reserve", "error_kind", "persistence")
		w.say(w.tr(i18n.Msg.SessionStartedButTelegramTopicTitleCouldNotUpdated))
		return
	}
	w.renameTopic(reservation, false)
}

func (w *worker) renameTopicTitle(title string) {
	if title == "" {
		w.say(w.commandUsage("title"))
		return
	}
	if w.key.thread == 0 {
		w.say(w.tr(i18n.Msg.TopicTitleRequiresTopic))
		return
	}
	if w.topicRenamePending {
		w.say(w.tr(i18n.Msg.TopicTitleRenamePending))
		return
	}
	if !w.consumeFinalAction() {
		return
	}
	reservation, err := w.b.db.ReserveExactTopicName(w.b.bot.ID, w.key.chat, w.key.thread, title)
	if err != nil {
		w.b.storeLog.Error("topic name reservation failed", "event", "topic_name_write_failed", "reason", "reserve", "error_kind", "persistence")
		w.say(w.tr(i18n.Msg.TopicTitleRenameFailed))
		return
	}
	w.renameTopic(reservation, true)
}

func (w *worker) renameTopic(reservation store.TopicNameReservation, manual bool) {
	w.topicRenamePending = true
	if w.topicRenameResults == nil {
		w.topicRenameResults = make(chan topicRenameResult, 1)
	}
	generation, chat, thread := w.binding.Generation, w.key.chat, w.key.thread
	tg, results, workerCtx := w.b.tg, w.topicRenameResults, w.ctx
	db, bot, storeLog, background := w.b.db, w.b.bot.ID, w.b.storeLog, &w.background
	background.Add(1)
	go func() {
		defer background.Done()
		ctx, cancel := context.WithTimeout(workerCtx, 10*time.Second)
		defer cancel()
		err := tg.EditForumTopic(ctx, chat, thread, reservation.Name)
		var settlementErr error
		var reason string
		switch {
		case err == nil:
			reason = "confirm"
			settlementErr = db.ConfirmTopicName(bot, chat, thread, reservation)
		case telegram.ClassifyError(err).Uncertain:
			reason = "retain"
			settlementErr = db.RetainTopicName(bot, chat, thread, reservation)
		default:
			reason = "release"
			settlementErr = db.ReleaseTopicName(bot, chat, thread, reservation)
		}
		if settlementErr != nil {
			storeLog.Error("topic name settlement failed", "event", "topic_name_write_failed", "reason", reason, "error_kind", "persistence")
		}
		select {
		case results <- topicRenameResult{generation: generation, manual: manual, err: err, persistenceFailed: settlementErr != nil}:
		case <-workerCtx.Done():
		}
	}()
}

func (w *worker) topicRenameFinished(result topicRenameResult) {
	defer w.beginConsumerPhase("result", "topic_rename_finished").end()
	w.topicRenamePending = false
	if w.ctx.Err() != nil {
		return
	}
	if result.manual {
		switch {
		case result.err == nil:
			w.say(w.tr(i18n.Msg.TopicTitleRenameAccepted))
		case telegram.ClassifyError(result.err).Uncertain:
			w.say(w.tr(i18n.Msg.TopicTitleRenameUnconfirmed))
		default:
			w.say(w.tr(i18n.Msg.TopicTitleRenameFailed))
		}
		return
	}
	if result.generation != w.binding.Generation {
		return
	}
	if result.err == nil && !result.persistenceFailed {
		return
	}
	if result.err != nil {
		w.log.Warn("new topic rename failed", "event", "topic_rename_failed", "error_kind", telegram.ClassifyError(result.err).Reason)
	}
	w.say(w.tr(i18n.Msg.SessionStartedButTelegramTopicTitleCouldNotUpdated))
}

func (w *worker) startInternal(resume bool, target, expectedCWD string, replace bool, expectedGeneration int64, fenced bool, expectedEpoch uint64) string {
	defer w.beginConsumerPhase("runtime", "start_internal").end()
	return w.startInternalWithArgs(resume, target, expectedCWD, replace, expectedGeneration, fenced, expectedEpoch, nil)
}

func (w *worker) startInternalWithArgs(resume bool, target, expectedCWD string, replace bool, expectedGeneration int64, fenced bool, expectedEpoch uint64, argsOverride *argsLaunch) string {
	if w.workspaceMove != nil {
		return w.tr(i18n.Msg.SessionOperationStillLoading)
	}
	if w.migrationLocked() {
		return w.tr(i18n.Msg.SessionMigrationUnresolvedCannotCreateSwitchBindings)
	}
	if _, connected := w.runtimeClient(); connected && !replace {
		return w.tr(i18n.Msg.InstanceAlreadyRunningUseNewFreshSessionCloseBefore)
	}
	if w.runtime == runtimeStarting {
		return w.tr(i18n.Msg.OMPAlreadyStarting)
	}
	if w.startIntent != nil && !w.restoring {
		return w.tr(i18n.Msg.PreviousSessionStartStillUncertainUseCloseBeforeStarting)
	}
	if (w.exportCancel != nil || w.deleteCancel != nil) && !w.restoring {
		return w.tr(i18n.Msg.OmpSessionOperationStillLoadingWaitFinish)
	}
	old, e := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return w.tr(i18n.Msg.FailedReadSession)
	}
	oldMissing := errors.Is(e, sql.ErrNoRows)
	renameTopic := !resume && !w.restoring && w.key.thread != 0 && oldMissing
	if oldMissing && !w.restoring {
		w.cancelResumeList()
		w.clearConfirmations()
	}
	previousGeneration := old.Generation
	if fenced {
		previousGeneration = expectedGeneration
	}
	nextGeneration := previousGeneration + 1
	var cwd, session string

	if resume {
		if w.restoring {
			if !savedSessionAvailable(target, expectedCWD) {
				return w.tr(i18n.Msg.Session.RestoreFailed)
			}
			cwd = expectedCWD
		} else if !validSessionID(target) {
			return w.commandUsage("resume")
		}
		if !w.restoring {
			cwd = expectedCWD
		}
		if !w.runtimeResuming && w.b.sessionInUseByOther(w, target) {
			return w.tr(i18n.Msg.SessionAlreadyRunningAnotherConversationCloseInstanceFirstUse)
		}
		session = target
	} else {
		cwd = target
		if !filepath.IsAbs(cwd) {
			return w.tr(i18n.Msg.InvalidWorkingDirectory)
		}
	}
	reuseSlot := replace && w.runtime == runtimeConnected && w.client != nil
	reserved := false
	if !reuseSlot {
		select {
		case w.b.slots <- struct{}{}:
			reserved = true
		default:
			return w.tr(i18n.Msg.InstanceLimitReached)
		}
	}
	if !resume {
		if e = os.MkdirAll(cwd, 0700); e != nil {
			if reserved {
				<-w.b.slots
			}
			return w.tr(i18n.Msg.FailedCreateWorkingDirectory)
		}
	}
	if !w.restoring {
		intentWorkspace := cwd
		if intentWorkspace == "" {
			intentWorkspace = old.Workspace
		}
		intent := store.StartIntent{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: w.key.thread, Workspace: intentWorkspace, Session: session, Generation: nextGeneration, Kind: "new"}
		if resume {
			intent.Kind = "resume"
		}
		previous := old
		if fenced {
			previous.Generation = previousGeneration
			if oldMissing || old.Generation != previousGeneration {
				previous.Running = false
			}
		}
		w.b.sessionMu.Lock()
		if resume && fenced && expectedEpoch != w.b.bindingsEpoch.Load() {
			w.b.sessionMu.Unlock()
			if reserved {
				<-w.b.slots
			}
			return w.tr(i18n.Msg.SessionListChangedUseResumeAgain)
		}
		if resume && w.b.deleteMatchesLocked(session) {
			w.b.sessionMu.Unlock()
			if reserved {
				<-w.b.slots
			}
			return w.tr(i18n.Msg.SessionDeletedTryAgainAfterOperationFinishes)
		}
		if !w.consumeFinalAction() {
			w.b.sessionMu.Unlock()
			if reserved {
				<-w.b.slots
			}
			return w.tr(i18n.Msg.ActionUnavailable)
		}
		e = w.b.db.PrepareStart(previous, intent)
		w.b.sessionMu.Unlock()
		if e != nil {
			if reserved {
				<-w.b.slots
			}
			return w.tr(i18n.Msg.FailedSaveStartupIntent, e.Error())
		}
		w.startIntent = &intent
		w.binding = old
		w.binding.Running = false
		if replace {
			w.clearQueue()
			w.teardownWorker(false)
			if reuseSlot {
				reserved = true
			}
			w.clearTask()
		}
	}
	if resume && (w.runtimeResuming || w.restoring) && !w.beginSessionRestore(w.binding.SessionID) {
		if reserved {
			<-w.b.slots
		}
		return w.tr(i18n.Msg.SavedSessionDeletedUsedElsewhereNoOMPProcessStarted)
	}
	w.beginRuntimeStart()
	var launch argsLaunch
	if argsOverride == nil {
		launch.index, _, launch.argv = w.b.selectedArgsPresetSnapshot(w.key)
	} else {
		launch = *argsOverride
	}
	c, e := omp.Start(w.ctx, omp.Config{Binary: w.b.cfg.OMP, CWD: cwd, Resume: session, ResumeModelFallback: true, Args: launch.argv, Environment: w.b.cfg.OMPEnvironment}, w.b.rpcLog)
	if e != nil {
		reason := omp.ClassifyError(e)
		if !errors.Is(w.ctx.Err(), context.Canceled) && reason != "cancelled" {
			w.log.Error("runtime startup failed", "event", "runtime_start_failed", "reason", reason, "generation", w.conversationGeneration())
		}
		if reserved {
			<-w.b.slots
		}
		w.runtimeStopped()
		if w.runtimeResuming || w.restoring {
			if !w.argsResuming {
				w.releaseSession()
			} else {
				w.sessionRuntimeStarting.Store(false)
				w.sessionRuntimeActive.Store(false)
			}
		} else {
			w.sessionRuntimeStarting.Store(false)
			w.sessionRuntimeActive.Store(false)
		}
		return w.startupFailureMessage(reason, resume)
	}
	w.runtimeStarted(c, launch.argv)
	defer w.beginConsumerPhase("runtime", "initialize_runtime").end()
	w.initMedia()
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	info, e := c.StartupInfo(ctx)
	cancel()
	if e != nil {
		w.logRuntimeEvent(slog.LevelError, "runtime_identity_invalid", "failure", "runtime session identity unavailable", "")
		w.closeFailedStart()
		return w.tr(i18n.Msg.CannotObtainOmpSessionIdentityWorkingDirectoryInstanceClosed)
	}
	// OMP can move a conversation to a continuation. A normal fork is not
	// a continuation and must not replace the requested session.
	if resume && !w.restoring && !strings.HasPrefix(strings.ToLower(info.ID), strings.ToLower(target)) &&
		!(sessionFileHeaderMatches(info.File, info.ID) && sessionContinuesFrom(info.File, target)) {
		w.closeFailedStart()
		return w.tr(i18n.Msg.ResumedSessionDidNotMatchRequestedOmpSessionID)
	}
	continuation := false
	if w.restoring {
		if !sameSessionFile(info.File, target) {
			continuation = sessionFileHeaderMatches(info.File, info.ID) && sessionFileContinuesFrom(info.File, target, old.SessionID)
			if !continuation {
				w.closeFailedStart()
				return w.tr(i18n.Msg.OmpDidNotRestoreSavedSessionFileInstanceClosed)
			}
		} else if w.runtimeResuming && !strings.EqualFold(info.ID, old.SessionID) {
			w.closeFailedStart()
			return w.tr(i18n.Msg.OmpDidNotRestoreSavedSessionIdentityInstanceClosed)
		}
	}
	if !resume {
		expectedCWD = cwd
	}
	if expectedCWD != "" && !sameWorkspace(info.CWD, expectedCWD) {
		w.closeFailedStart()
		return w.tr(i18n.Msg.OmpSelectedDifferentWorkingDirectoryInstanceClosed)
	}
	claimFile := info.File
	if w.runtimeResuming && !continuation {
		claimFile = old.Session
	}
	var claimed bool
	if w.runtimeResuming && continuation {
		// Keep the saved identity reserved until the new binding commits.
		claimed = w.reserveContinuation(info.File, info.ID)
	} else {
		claimed = w.claimSessionAt(claimFile, info.File, info.ID)
	}
	if !claimed {
		w.closeFailedStart()
		return w.tr(i18n.Msg.OmpSessionUnavailableAlreadyUseAnotherConversation)
	}
	var defaultModel omp.Model
	if w.argsResuming {
		ctx, cancel = context.WithTimeout(w.ctx, 30*time.Second)
		defaultModel, info.Thinking, e = c.SetModelRole(ctx, "default")
		cancel()
		if e != nil {
			w.closeFailedStart()
			return w.tr(i18n.Msg.ModelSwitchCouldNotConfirmedUseStatusCheckActual)
		}
	}
	ctx, cancel = context.WithTimeout(w.ctx, 3*time.Second)
	configuredThinking, thinkingErr := c.ResolveThinking(ctx, info.Thinking)
	cancel()
	if thinkingErr != nil {
		if c.Stopping() {
			w.closeFailedStart()
			return w.tr(i18n.Msg.CannotQueryOmpThinkingConfigurationInstanceClosed)
		}
		configuredThinking = ""
	}
	ctx, cancel = context.WithTimeout(w.ctx, 30*time.Second)
	_, e = c.Call(ctx, "set_host_tools", map[string]any{"tools": telegramSendTools})
	cancel()
	if e != nil {
		w.closeFailedStart()
		return w.tr(i18n.Msg.CannotRegisterTelegramAttachmentDeliveryInstanceClosed)
	}
	binding := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: w.key.thread, Workspace: info.CWD, Session: info.File, SessionID: info.ID, Generation: nextGeneration, LastUsedAt: old.LastUsedAt, Running: true}
	binding.AutoSessionNamePending = !resume && !w.restoring && w.b.cfg.AutoSessionName

	if w.runtimeResuming {
		binding = old
		if continuation {
			binding.Session = info.File
			binding.SessionID = info.ID
			// Save clears naming eligibility when the session identity changes.
			binding.AutoSessionNamePending = false
			e = w.commitContinuation(binding)
		}
	} else {
		e = w.b.commitStartWithArgs(w.key, binding, launch.index, old)
	}
	if e != nil {
		w.b.storeLog.Error("session binding persistence failed", "event", "binding_write_failed", "reason", "commit_start", "error_kind", "persistence")
		w.closeFailedStart()
		return w.tr(i18n.Msg.FailedSaveSessionBindingInstanceClosed)
	}
	w.binding = binding
	planReady := w.initRuntimePlan(info.PlanSnapshot, resume)
	if !planReady {
		w.closeFailedStart()
		return w.tr(i18n.Msg.FailedReadSessionState)
	}
	if w.argsResuming {
		saved := w.saveModelRole(confirmedModelRole{name: "default", model: defaultModel})
		if !saved {
			w.say(w.tr(i18n.Msg.ModelRoleNotSaved))
		}
	} else if resume {
		w.restoreModelRole()
	}
	w.configuredThinking = configuredThinking
	w.startIntent = nil
	w.lastPreview = ""
	w.previewID = 0
	w.touchActivity()
	if !w.runtimeResuming {
		w.touchBinding()
	}
	if !w.runtimeResuming {
		if replace {
			w.logSessionEvent("session_replace", "replace", "session replaced", info.ID)
		} else if resume {
			w.logSessionEvent("session_resume", "resume", "session resumed", info.ID)
		} else {
			w.logSessionEvent("session_new", "new", "session created", info.ID)
		}
	}
	runtimeReason := "new"
	if resume {
		runtimeReason = "resume"
	}
	if w.runtimeResuming {
		runtimeReason = "lazy"
	}
	w.logRuntimeEvent(slog.LevelInfo, "runtime_connected", runtimeReason, "runtime connected", info.ID)
	w.refreshCommandCatalog(c)
	if renameTopic {
		w.renameNewTopic(info.CWD)
	}
	if !w.runtimeResuming {
		w.say(w.tr(i18n.Msg.OmpReadyWorkspaceSession, info.CWD, info.ID))
	}
	w.announceDefaultModelFallback(c)
	return ""
}

func (w *worker) startupFailureMessage(reason string, resume bool) string {
	var hint string
	switch reason {
	case "startup_timeout_pending_confirm":
		hint = w.tr(i18n.Msg.StartupTimeoutPendingConfirm)
	case "startup_timeout_pending_ui":
		hint = w.tr(i18n.Msg.StartupTimeoutPendingUI)
	}
	if w.runtimeResuming {
		message := w.tr(i18n.Msg.FailedResumeReleasedOMPSessionNoPromptSubmitted)
		if hint != "" {
			return hint + "\n" + message
		}
		return message
	}
	if hint != "" {
		return hint + "\n" + w.tr(i18n.Msg.StartupOutcomeUnconfirmedUseClose)
	}
	if resume {
		return w.tr(i18n.Msg.FailedResumeOmpStartupOutcomeUncertainUseCloseBefore)
	}
	return w.tr(i18n.Msg.FailedStartOmpStartupOutcomeUncertainUseCloseBefore)
}

func (w *worker) announceDefaultModelFallback(client *omp.Client) {
	if !client.UsedDefaultModelFallback() || w.modelFallbackNoticeID == client.ID() {
		return
	}
	w.modelFallbackNoticeID = client.ID()
	w.say(w.tr(i18n.Msg.Session.DefaultModelFallback))
}
func (w *worker) handle(in incoming) {
	w.plan.announced = false
	phase := "input"
	if in.callback != nil {
		phase = "callback"
	}
	span := w.beginConsumerPhase(phase, "handle")
	span.inboxID = in.id
	defer span.end()
	if in.callback == nil && in.msg != nil && w.key.thread != 0 && (in.msg.ForumTopicCreated != nil || in.msg.ForumTopicEdited != nil) {
		name := ""
		if in.msg.ForumTopicCreated != nil {
			name = in.msg.ForumTopicCreated.Name
		}
		if in.msg.ForumTopicEdited != nil {
			name = in.msg.ForumTopicEdited.Name
		}
		if name != "" {
			if err := w.b.db.ObserveTopicName(w.b.bot.ID, w.key.chat, w.key.thread, name); err != nil {
				w.b.storeLog.Error("observed topic name persistence failed", "event", "topic_name_write_failed", "reason", "observe", "error_kind", "persistence")
				w.b.fail(err)
				w.cancel()
				return
			}
		}
		w.mark(in.id, "ignored")
		return
	}
	if w.workspaceMove != nil {
		allowStop := false
		if in.callback == nil && in.msg != nil && !in.msg.HasAttachment() {
			command, _, foreign := parseSlashInvocation(strings.TrimSpace(in.msg.Text), w.b.bot.Username)
			allowStop = !foreign && command == "/stop"
		}
		if !allowStop {
			if in.callback != nil {
				ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
				_ = w.b.tg.AnswerCallback(ctx, in.callback.ID, w.tr(i18n.Msg.OmpSessionOperationStillLoadingWaitFinish))
				cancel()
			} else {
				w.say(w.tr(i18n.Msg.OmpSessionOperationStillLoadingWaitFinish))
			}
			w.mark(in.id, store.InboxCancelled)
			return
		}
	}

	if w.deferAutoSessionNameInput(in) {
		return
	}
	w.cancelAutoSessionName()
	w.cancelArgsApply(true)
	if !w.managedRun() || w.replyStatus.pending == nil {
		w.flushReplyStatus()
	}
	w.statusReleaseClientID = 0
	w.touchLogicalActivity()
	if in.callback == nil && w.routeAskInput(&in) {
		return
	}
	if in.callback == nil && w.routeFollowupInput(&in) {
		return
	}
	if w.handleMigrationIncoming(in) {
		return
	}
	if in.callback != nil {
		if strings.HasPrefix(in.callback.Data, btwPrefix) {
			w.btwCallback(in)
			return
		}
		if w.handleFinalAction(in) {
			return
		}
		if !w.mark(in.id, "submitted") {
			return
		}
		if w.callback(in.callback) == callbackUncertain {
			w.mark(in.id, "uncertain")
		} else {
			w.mark(in.id, "done")
		}
		return
	}
	if in.msg.HasAttachment() {
		if in.msg.MediaGroupID != "" {
			w.collectAlbum(in)
			return
		}
		if w.researchRestorePending() {
			w.mark(in.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
			return
		}
		if _, err := w.ensureRuntime(); err != nil {
			if w.ctx.Err() != nil {
				return
			}
			w.say(w.errorText(err))
			w.mark(in.id, "done")
			return
		}
		if w.pendingInputFull() {
			w.say(w.tr(i18n.Msg.Queue.Full))
			if w.mark(in.id, "cancelled") {
				w.log.Warn("task queue rejected", "event", "queue_rejected", "inbox_id", in.id, "reason", "worker_queue_full")
			}
			return
		}
		if w.plan.reset {
			w.rejectPlanInput(in.id)
			return
		}
		w.queueMedia(in)
		return
	}
	text := strings.TrimSpace(in.msg.Text)
	if text == "" {
		w.mark(in.id, "ignored")
		return
	}
	if !strings.HasPrefix(text, "/") {
		if w.taskActive() {
			if _, err := w.ensureRuntime(); err != nil {
				if w.ctx.Err() == nil {
					w.say(w.errorText(err))
					w.mark(in.id, store.InboxCancelled)
				}
				return
			}
		}
		w.routePrompt(in, text)
		return
	}
	w.handleSlash(in, text)
}

// handleSlash is shared by authorized messages and claimed command shortcuts.
func (w *worker) handleSlash(in incoming, text string) {
	cmd, tail, foreign := parseSlashInvocation(text, w.b.bot.Username)
	if foreign {
		w.mark(in.id, "ignored")
		return
	}
	if w.workspaceMove != nil && cmd != "/stop" {
		w.say(w.tr(i18n.Msg.OmpSessionOperationStillLoadingWaitFinish))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	if cmd == "/guided-goal" {
		cmd = "/guided_goal"
	}
	if !knownBridgeCommand(cmd) {
		w.routeSlashInput(in, text, false)
		return
	}
	arg := slashCommandArguments(tail)
	if cmd == "/pause" {
		w.handlePause(in, arg)
		return
	}
	if cmd == "/tan" {
		w.handleTan(in, arg)
		return
	}
	if cmd == "/btw" {
		w.handleBtw(in, arg)
		return
	}
	if cmd == "/goal" {
		w.handleGoalCommand(in, arg)
		return
	}
	if cmd == "/guided_goal" {
		w.beginGoalOperation(in, "guided", strings.TrimSpace("/guided-goal "+arg))
		return
	}
	if cmd == "/loop" {
		w.handleLoop(in, arg)
		return
	}
	if cmd == "/fast" {
		text := "/fast"
		if arg != "" {
			text += " " + arg
		}
		w.beginNativeControl(in, text)
		return
	}
	if cmd == "/move" {
		w.beginWorkspaceMove(in, arg)
		return
	}
	if cmd == "/review" {
		prompt := "/review"
		if arg != "" {
			prompt += " " + arg
		}
		w.enqueueReviewPrompt(in, prompt)
		return
	}
	if cmd == "/followup" {
		if arg == "" {
			w.say(w.commandUsage("followup"))
			w.mark(in.id, "done")
			return
		}
		if managedCommand(arg, w.b.bot.Username) {
			w.mark(in.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.ManagedDirect))
			return
		}
		if planChoice(arg, w.b.bot.Username) != "" {
			// Quoting a message must not turn a mode switch into model text.
			w.enqueuePreparedPrompt(in, arg, arg)
		} else {
			w.enqueuePrompt(in, arg)
		}
		return
	}
	if !w.mark(in.id, "submitted") {
		return
	}
	defer w.mark(in.id, "done")
	switch cmd {
	case "/help", "/start":
		if !w.consumeFinalAction() {
			return
		}
		w.showCommandHelp(cmd, arg)
	case "/lang":
		w.handleLanguageCommand(arg)
	case "/new":
		workspace, err := w.newWorkspace(arg)
		if err != nil {
			w.say(w.errorText(err))
			return
		}
		if w.binding.Running {
			w.confirm(confirmation{action: "new", workspace: workspace, user: in.msg.From.ID}, w.tr(i18n.Msg.StartNewOmpSessionExistingFilesSessionHistoryWill, workspace), []string{w.tr(i18n.Msg.Confirm), w.tr(i18n.Msg.Cancel)})
		} else {
			w.start(false, workspace, "", false)
		}
	case "/resume":
		if arg == "" {
			w.requestResumeList(in.msg.From.ID)
		} else {
			w.start(true, arg, "", true)
		}
	case "/args":
		w.handleArgsCommand(arg, in.msg.From.ID)
	case "/export":
		format, sessionID, ok := parseExportArgs(arg)
		if !ok {
			w.say(w.commandUsage("export"))
			return
		}
		if sessionID == "" {
			w.requestExportList(in.msg.From.ID, format)
		} else {
			w.requestDirectExport(in.msg.From.ID, format, sessionID)
		}
	case "/bindings":
		if arg != "" && arg != "old" {
			w.say(w.commandUsage("bindings"))
			return
		}
		if !w.consumeFinalAction() {
			return
		}
		w.showBindings(in.msg.From.ID, arg == "old", 0)
	case "/close":
		if !w.closeLogicalSession() {
			return
		}
		w.say(w.tr(i18n.Msg.InstanceClosedSessionPreserved))
	case "/stop":
		w.stop()
	case "/queue":
		if arg != "" {
			w.say(w.commandUsage("queue"))
			return
		}
		if !w.consumeFinalAction() {
			return
		}
		w.showQueue(in.msg.From.ID)
	case "/status":
		w.status(statusOverview)
	case "/context":
		if arg != "" {
			w.say(w.commandUsage("context"))
			return
		}
		w.status(statusContext)
	case "/doctor":
		if arg != "" {
			w.say(w.commandUsage("doctor"))
			return
		}
		w.runDoctor()
	case "/update":
		if arg != "" {
			w.say(w.commandUsage("update"))
			return
		}
		w.checkUpdate()
	case "/title":
		w.renameTopicTitle(arg)
	case "/name":
		w.beginSessionName(arg)
	case "/model":
		if arg == "" {
			w.showModelPicker(in.msg.From.ID)
			return
		}
		provider, model, ok := strings.Cut(arg, "/")
		if !ok || provider == "" || model == "" {
			w.say(w.commandUsage("model"))
			return
		}
		w.switchModel(provider, model)
	case "/thinking":
		if arg != "" {
			w.say(w.commandUsage("thinking"))
			return
		}
		w.showThinkingPicker(in.msg.From.ID)
	case "/handoff":
		w.handoff(arg)
	case "/compact":
		if arg != "" {
			w.say(w.commandUsage("compact"))
			return
		}
		if w.sessionControlBusy() {
			w.say(w.tr(i18n.Msg.IdleInstanceRequired))
			return
		}
		client, err := w.ensureRuntime()
		if err != nil {
			w.say(w.errorText(err))
			return
		}
		if !w.consumeFinalAction() {
			return
		}
		w.beginSessionOperation(sessionOperationCompact)
		w.touchActivity()
		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		var messageID int64
		if message, err := w.b.tg.Send(ctx, w.key.chat, w.key.thread, w.tr(i18n.Msg.Compacting), telegram.SendOptions{}); err == nil {
			messageID = message.MessageID
		}
		cancel()
		w.startOperation("compact", client, func(ctx context.Context) (json.RawMessage, error) {
			if _, err := client.Call(ctx, "compact", nil); err != nil {
				return nil, err
			}
			stateCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			// Usage lookup cannot turn confirmed compaction into a failure.
			state, err := client.Call(stateCtx, "get_state", nil)
			if err != nil {
				return nil, nil
			}
			return state, nil
		}, 0, "", messageID)
	}
}
func (w *worker) handoff(instructions string) {
	local := instructions == "--local"
	if !local {
		for _, word := range strings.FieldsFunc(instructions, slashCommandWhitespace) {
			if word == "--local" || strings.HasPrefix(word, "--local=") {
				w.say(w.commandUsage("handoff"))
				return
			}
		}
	}
	if w.sessionControlBusy() || len(w.queue) != 0 {
		w.say(w.tr(i18n.Msg.WaitCurrentTaskQueueFinishBeforeHandoff))
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		w.say(w.errorText(err))
		return
	}
	if !w.consumeFinalAction() {
		return
	}
	var fields map[string]any
	if local {
		fields = map[string]any{"local": true}
	} else if instructions != "" {
		fields = map[string]any{"customInstructions": instructions}
	}
	w.beginSessionOperation(sessionOperationHandoff)
	w.touchActivity()
	w.startOperation("handoff", client, func(ctx context.Context) (json.RawMessage, error) {
		return client.Call(ctx, "handoff", fields)
	}, 0, "", local)
	w.say(w.tr(i18n.Msg.HandoffRequested))
}
func (w *worker) status(view statusView) {
	if w.controlInProgress() {
		w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
		return
	}
	w.b.sessionMu.Lock()
	occupied := w.binding.SessionID != "" && w.b.sessionMatchesLocked(w, w.binding.SessionID)
	w.b.sessionMu.Unlock()
	if occupied {
		w.say(w.tr(i18n.Msg.SavedSessionUseAnotherConversationRunStatusThereClose))
		return
	}
	temporary := w.runtime == runtimeReleased && w.binding.Running
	client, connected := w.runtimeClient()
	if !connected {
		if !temporary {
			n, _ := w.b.db.Uncertain()
			w.say(w.tr(i18n.Msg.NoInstanceRunningGlobalUncertainRecordsUseResumeRestore, n) + w.statusArgsPreset())
			return
		}
		var err error
		client, err = w.ensureRuntime()
		if err != nil {
			w.say(w.errorText(err))
			return
		}
	}
	mode := &statusModeResult{view: view, temporary: temporary, boundSession: w.binding.SessionID}
	queryResearch := view == statusOverview && w.researchAvailable(client)
	if !w.consumeFinalAction() {
		return
	}
	w.beginControlOperation(controlStatus)
	statusCtx, statusCancel := context.WithCancel(w.ctx)
	w.statusCancel = statusCancel
	w.startOperation("status", client, func(ctx context.Context) (json.RawMessage, error) {
		defer statusCancel()
		stop := context.AfterFunc(ctx, statusCancel)
		defer stop()
		ctx = statusCtx
		if view == statusContext {
			// This optional RPC has no session identity or idle evidence. Always
			// finish with get_state, also used for totals on older runtimes.
			detailCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			data, err := client.Call(detailCtx, "get_context_breakdown", nil)
			cancel()
			if err == nil {
				mode.breakdown = data
			}
		}
		if queryResearch {
			catalog := client.CommandCatalog()
			mode.epoch, mode.sessionID = catalog.Epoch, catalog.SessionID
			modeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			enabled, err := client.AutoresearchMode(modeCtx)
			cancel()
			mode.known, mode.enabled = err == nil, enabled
		}
		return client.Call(ctx, "get_state", nil)
	}, 0, "", mode)
	if temporary {
		// Arm before the actor can consume events; the result must not rearm it.
		w.statusReleaseClientID = client.ID()
	}
}

func (w *worker) cancelStatusForControl() {
	if w.statusCancel == nil {
		return
	}
	w.statusCancel()
	w.statusCancel = nil
	if w.controlOp == controlStatus {
		w.endControlOperation()
	}
}

// promptInlineCount reserves the longest possible uint64 request ID before dispatch.
func promptInlineCount(message string, images []media.Image, limit int) (int, bool) {
	base, _ := json.Marshal(struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Message string `json:"message"`
	}{Type: "prompt", ID: "18446744073709551615", Message: message})
	used := len(base) + 1 // Newline framing.
	if used > limit {
		return 0, false
	}
	used += len(`,"images":[]`)
	for i, image := range images {
		withoutData := image
		withoutData.Data = ""
		encoded, _ := json.Marshal(withoutData)
		additional := len(encoded) + len(image.Data) // Base64 needs no JSON escaping.
		if i > 0 {
			additional++
		}
		if used+additional > limit {
			return i, true
		}
		used += additional
	}
	return len(images), true
}

func (w *worker) dispatch() {
	defer w.beginConsumerPhase("dispatch", "dispatch").end()
	defer w.dispatchAutoSessionName()
	w.dispatchDeferredSteers()
	if w.plan.refresh && !w.taskActive() && !w.sessionControlBusy() && w.client != nil {
		w.checkPlanState(time.Now(), false)
	}
	if !w.canDispatch() {
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		w.resumeFailed = true
		w.say(w.errorText(err))
		return
	}
	if w.plan.reset {
		// Lazy resume may have discovered the reset after admission. Never
		// keep these inputs for replay after the user has chosen a mode.
		w.clearQueue()
		return
	}
	if w.queue[0].preparing {
		return
	}
	if !w.nativeCommandDispatchReady(client) {
		return
	}
	if w.plan.refresh && w.queue[0].nativeName == "autoresearch" {
		// Starting admission would invalidate the pending Plan snapshot.
		return
	}
	if !w.researchDispatchReady(client) {
		return
	}
	if !w.queuedCommandDispatchReady(client) {
		return
	}
	w.invalidateResearchAdmission()
	q := w.queue[0]
	planning := w.planCommand(q) && client.CommandCatalog().HasBuiltinCommand("plan")
	choice := w.queuePlanChoice(q)
	if planning && w.research.enabled || w.plan.tracked && q.nativeName == "autoresearch" && !w.research.enabled {
		if choice != "" {
			w.clearQueue()
		} else {
			w.cancelQueuedTask(q.id)
		}
		w.say(w.tr(i18n.Msg.PlanConflict))
		return
	}
	// Preserve queue order, but don't let a local prompt ACK release later
	// work. OMP also acknowledges commands that refused the mode change.
	if choice != "" {
		tracked := w.trackPlan(true)
		if !tracked {
			return
		}
		w.removeQueued(q.id)
		w.beginNativeControl(incoming{id: q.id}, choice)
		return
	}
	inline, fits := promptInlineCount(q.text, q.images, client.FrameLimit())
	w.queue[0] = queued{}
	w.queue = w.queue[1:]
	if !fits {
		w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
		if w.mark(q.id, "failed") {
			w.logQueuedTaskComplete(q.id, "failed")
			w.say(w.tr(i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted))
		}
		return
	}
	if inline < len(q.images) {
		clear(q.images[inline:])
		q.images = q.images[:inline]
	}
	if planning {
		tracked := w.trackPlan(true)
		if !tracked {
			w.mark(q.id, store.InboxCancelled)
			w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
			return
		}
	}
	if !w.submit(q) {
		w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
		return
	}
	w.pendingSubmission = &pendingSubmission{q: q}
	w.beginRootSubmission(q)
	w.sendRootPrompt(client, q, nil, 0)
}

func (w *worker) sendRootPrompt(client *omp.Client, q queued, admission *goalCommand, through uint64) {
	fields := map[string]any{"message": q.text}
	if len(q.images) > 0 {
		fields["images"] = q.images
	}
	requestID := client.ReserveRequestID()
	w.rootRequestID = requestID
	kind := "prompt"
	if q.kind == queuedNativeCommand {
		kind = "native_prompt"
	}
	p := w.pendingSubmission
	review := w.beginPlanReviewRoot(p)
	w.startOrderedOperation(kind, client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		return client.CallGuardedWithEventCutoff(ctx, requestID, "prompt", fields, &p.cutoff, func() error {
			if admission != nil {
				err := admission.checkSubmission(client, through)
				if err != nil {
					return err
				}
			}
			if review != nil && !review.available(client) {
				return errPlanReviewUnavailable
			}
			p.firstEvent.Store(client.QueuedEventSequence() + 1)
			return nil
		})
	}, q.id, "")
}

// The reader counts events at the response, independently of how far the
// worker has drained the event channel. Preserve the original root and its
// request ID while routing earlier turn events away from its delivery state.
func (w *worker) finishPromptSubmission(result operationResult) {
	p := w.pendingSubmission
	w.pendingSubmission = nil
	if p != nil {
		prefixReady := w.holdPendingPrefix(p, result.events)
		if !prefixReady {
			w.failPendingSubmission()
			return
		}
	}
	if w.planReview != nil {
		handled := w.planReviewSubmitted(p, result)
		if handled {
			return
		}
	}
	if w.steerFence.run != nil && result.err != nil {
		w.nativeRunSubmissionFailed(result.err, p)
		return
	}
	if w.steerFence.active && result.err != nil {
		w.retireTaskRuntime(w.tr(i18n.Msg.Task.SubmissionUncertain))
		return
	}
	if errors.Is(result.err, omp.ErrRequestTooLarge) {
		w.finishCancelled(w.tr(i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted))
		return
	}
	if result.err != nil {
		if p != nil && !p.uiObserved && omp.IsBusyRejection(result.err) {
			// Abort is queued behind this prompt. A definite rejection lets
			// us settle the stopped task even if the abort itself later fails.
			stopped := p.stopRequested || w.controlOp == controlAbort
			var settled bool
			if stopped {
				// The rejected prompt never put its attachments in session history.
				w.b.discardIncoming(w.activeAttachmentDir, w.mediaTaskLogger(p.q.id))
				w.activeAttachmentDir = ""
				settled = w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion))
			} else {
				settled = w.abortTaskSubmission()
			}
			if !settled {
				return
			}
			for _, raw := range p.held {
				w.event(raw)
			}
			if !stopped {
				w.deferBusySubmission(p.q)
			}
			return
		}
		notice := w.tr(i18n.Msg.SubmissionFailedOutcomeUncertainTaskWillNotReplayedAutomatically)
		w.clearQueue()
		w.retireTaskRuntime(notice)
		return
	}
	if p != nil {
		w.drainPromptEvents(p, result.events)
		// A correlated local result or a post-ACK terminal event can finish
		// the root before the actor handles the acknowledgment itself.
		if w.active != p.q.id {
			return
		}
	}
	w.touchBinding()
	if w.research.root {
		w.research.accepted = true
		if c := w.research.control; c != nil && c.intent == "local" {
			c.accepted = true
			w.researchControlMode(c, "postmode")
			return
		}
		// Only the canonical research handler requires correlated local completion.
		if w.research.command {
			return
		}
	}
	var response struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	if json.Unmarshal(result.data, &response) == nil && response.AgentInvoked != nil && !*response.AgentInvoked {
		if w.steerFence.run != nil {
			w.retireTaskRuntime(w.tr(i18n.Msg.NativeRunFailed))
			return
		}
		if w.reviewCancelled {
			w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion))
			return
		}
		if result.kind == "native_prompt" {
			w.finishLocalCommandSubmission()
			return
		}
		if w.steerFence.active {
			w.deferSteeredTerminal(rpcEvent{})
		} else {
			w.finishTerminal(rpcEvent{})
		}
	}
	if response.AgentInvoked != nil && *response.AgentInvoked {
		w.activeInputKind = queuedPrompt
		w.reviewCancelled = false
	}
}

// abortTaskSubmission drops the optimistic task state created when the prompt
// was sent, without settling its inbox row, media, or runtime.
func (w *worker) abortTaskSubmission() bool {
	// Retire the rejected attempt's UI while its inbox identity is still
	// available, including a send whose Telegram acknowledgment is pending.
	if w.previewRetirement != nil || w.previewID != 0 {
		retired := w.retirePreview(0, 0, 0)
		if !retired {
			return false
		}
	}
	// Never reuse a turn number: a retry has the same inbox ID as this attempt.
	w.activeAttachmentDir = ""
	// Only unsent guidance can follow a definitely rejected root. Keep
	// the old owner until the worker dispatches that same inbox again.
	guidance := w.deferredSteers
	w.deferredSteers = nil
	w.clearTask()
	w.deferredSteers = guidance
	for i := range guidance {
		guidance[i].retry = true
	}
	w.clearTaskConfirmations()
	w.resetAssistantResult()
	w.progress = progressState{}
	w.stopTyping()
	w.resetIdleProbe()
	return true
}

func (w *worker) failPendingSubmission() {
	w.clearQueue()
	w.retireTaskRuntime(w.tr(i18n.Msg.SubmissionFailedOutcomeUncertainTaskWillNotReplayedAutomatically))
}

// holdPendingPrefix reads every event the RPC reader counted before the
// prompt acknowledgment. The actor may otherwise process the response first
// and misattribute those pre-admission events to the new task.
func (w *worker) holdPendingPrefix(p *pendingSubmission, through uint64) bool {
	client := w.client
	if w.rpcEventsConsumed+uint64(len(p.held)) >= through {
		return true
	}
	if client == nil {
		return false
	}
	for w.rpcEventsConsumed+uint64(len(p.held)) < through {
		select {
		case raw, open := <-client.Events():
			if !open {
				return false
			}
			_, held := w.holdPendingEvent(p, raw)
			if !held {
				return false
			}
		case <-w.ctx.Done():
			return false
		case <-client.Done():
			return false
		}
	}
	return true
}

// deferBusySubmission keeps a prompt that omp refused before admission queued
// behind the running turn. Attachments and task ownership stay untouched
// because the task was never started. Resubmission waits for an idle probe.
func (w *worker) deferBusySubmission(q queued) {
	err := w.b.db.ReopenSubmission(q.id)
	if err != nil {
		w.b.storeLog.Error("inbox state rollback failed", "event", "inbox_state_write_failed", "reason", "runtime_busy", "inbox_id", q.id)
		w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
		w.b.fail(err)
		w.cancel()
		return
	}
	q.busyRetries++
	if q.busyRetries >= maxBusySubmissionAttempts {
		w.failBusySubmission(q)
		return
	}
	w.queue = append([]queued{q}, w.queue...)
	w.busyRetryID = q.id
	w.busyRetryAt = time.Now().Add(busyProbeDelay(q.busyRetries))
	w.log.Info("prompt deferred behind a running turn", "event", "prompt_deferred", "reason", "runtime_busy", "inbox_id", q.id)
}

func (w *worker) resetBusyRetry() {
	w.busyRetryID = 0
	w.busyRetryAt = time.Time{}
	w.busyProbeActive = false
	w.busyProbeErrors = 0
}

func (w *worker) removeQueued(id int64) {
	for i, item := range w.queue {
		if item.id == id {
			w.queue = append(w.queue[:i], w.queue[i+1:]...)
			return
		}
	}
}

func (w *worker) failBusySubmission(q queued) {
	w.cancelDeferredSteers()
	w.resetBusyRetry()
	w.removeQueued(q.id)
	w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
	if w.mark(q.id, "failed") {
		w.logQueuedTaskComplete(q.id, "failed")
		w.say(w.tr(i18n.Msg.PromptNotSubmittedSessionStayedBusy))
	}
}

func busyProbeDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 4 {
		attempt = 4
	}
	delay := busyProbeBackoffBase << (attempt - 1)
	if delay > busyProbeBackoffMax {
		delay = busyProbeBackoffMax
	}
	return delay
}

// An external turn may end before its automatic compaction. Keep probing
// either missing terminal event, even without a rejected prompt or queue.
func (w *worker) maybeProbeBusyRuntime(now time.Time) {
	if w.busyRetryID != 0 && (len(w.queue) == 0 || w.queue[0].id != w.busyRetryID) {
		w.resetBusyRetry()
	}
	if !w.externalTurn && !w.compacting && w.busyRetryID == 0 {
		return
	}
	if w.busyProbeActive || now.Before(w.busyRetryAt) || w.client == nil || w.rpcOperationActive {
		return
	}
	if w.pendingSubmission != nil || w.taskActive() || w.controlInProgress() || w.sessionOperationActive() {
		return
	}
	client := w.client
	w.busyProbeActive = true
	w.startOrderedOperation("busy_state", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		probeCtx, cancel := context.WithTimeout(ctx, idleProbeTimeout)
		defer cancel()
		return client.CallWithEventBoundary(probeCtx, "get_state", nil)
	}, w.busyRetryID, "", w.rpcLastAgentStart)
}

func (w *worker) busyProbeFinished(result operationResult) {
	if !w.busyProbeActive || result.active != w.busyRetryID || result.generation != w.binding.Generation || result.turn != w.turn {
		return
	}
	if result.clientID != 0 && (w.client == nil || w.client.ID() != result.clientID) {
		return
	}
	start, tracked := result.meta.(uint64)
	if tracked && start != w.rpcLastAgentStart {
		return
	}
	w.busyProbeActive = false
	if w.controlInProgress() || w.sessionOperationActive() {
		return
	}
	if w.busyRetryID != 0 && (len(w.queue) == 0 || w.queue[0].id != w.busyRetryID) {
		w.resetBusyRetry()
		return
	}
	idle, valid := confirmedRuntimeIdle(result.data)
	if result.err != nil || result.cancelled || !valid {
		w.busyProbeErrors++
		if w.busyProbeErrors >= maxBusyProbeErrors {
			// Retire the unobservable process, not the logical session or the
			// definitely unsubmitted queue. Never infer a completed report.
			w.compacting = false
			w.releaseRuntimeWithReason(true, "failure")
			return
		}
		w.busyRetryAt = time.Now().Add(busyProbeDelay(w.busyProbeErrors))
		return
	}
	w.busyProbeErrors = 0
	// A state response can overtake a terminal event or be overtaken by a
	// new start. A valid busy state is not a failure, regardless of duration.
	current := result.events == w.rpcEventsConsumed && (w.client == nil || !w.client.BufferedOutput())
	if !idle || !current {
		w.busyRetryAt = time.Now().Add(busyProbeBackoffMax)
		return
	}
	w.externalAssistant = ""
	w.externalTurn = false
	w.compacting = false
	w.resetBusyRetry()
}

func (w *worker) beginRootSubmission(q queued) {
	w.beginTask(q)
	w.stopTyping()
	w.resetIdleProbe()
	w.clearAwaitingContinuation()
	w.progress = progressState{StartedAt: time.Now(), ActiveTools: make(map[string]progressTool)}
	w.logTaskSubmit(q.id)
	w.progressSuppressed = false
	w.resetAssistantResult()
	w.lastPreview = ""
	w.previewID = 0
	w.previewStopToken = ""
}

func (w *worker) enqueuePrompt(in incoming, text string) {
	w.enqueuePreparedPrompt(in, preparePromptText(in.msg, text), text)
}

func (w *worker) enqueueReviewPrompt(in incoming, review string) {
	w.enqueuePreparedPrompt(in, prepareReviewPrompt(in.msg, review), review)
	if last := len(w.queue) - 1; last >= 0 && w.queue[last].id == in.id {
		w.queue[last].bridgeReview = true
	}
}

func (w *worker) enqueuePreparedPrompt(in incoming, prompt, displayText string) {
	if w.plan.reset {
		w.rejectPlanInput(in.id)
		return
	}
	if _, err := w.ensureRuntime(); err != nil {
		if w.ctx.Err() != nil {
			return
		}
		w.say(w.errorText(err))
		w.mark(in.id, "done")
		return
	}
	if w.plan.reset {
		w.rejectPlanInput(in.id)
		return
	}
	if w.pendingInputFull() {
		w.say(w.tr(i18n.Msg.Queue.Full))
		if w.mark(in.id, "cancelled") {
			w.log.Warn("task queue rejected", "event", "queue_rejected", "inbox_id", in.id, "reason", "worker_queue_full")
		}
		return
	}
	if !w.consumeFinalAction() {
		return
	}
	w.queue = append(w.queue, queued{id: in.id, user: in.msg.From.ID, replyTo: in.msg.MessageID, text: prompt, displayText: displayText})
}
func (w *worker) logQueuedTaskComplete(inboxID int64, result string) {
	if inboxID == 0 {
		return
	}
	attrs := []slog.Attr{
		slog.String("event", "task_complete"),
		slog.Int64("inbox_id", inboxID),
		slog.String("result", result),
		slog.Int64("generation", w.binding.Generation),
	}
	if validSessionID(w.sessionID) {
		attrs = append(attrs, slog.String("session_id", w.sessionID))
	}
	w.log.LogAttrs(context.Background(), slog.LevelInfo, "task completed", attrs...)
}

func (w *worker) taskCompletionAttrs(inboxID int64, result string) []slog.Attr {
	if inboxID == 0 {
		return nil
	}
	attrs := []slog.Attr{
		slog.String("event", "task_complete"),
		slog.Int64("inbox_id", inboxID),
		slog.String("result", result),
		slog.Int64("generation", w.binding.Generation),
		slog.Uint64("turn", w.turn),
	}
	if w.client != nil {
		attrs = append(attrs, slog.Uint64("client_id", w.client.ID()))
	}
	if started := w.progress.StartedAt; !started.IsZero() {
		duration := time.Since(started).Milliseconds()
		if duration < 0 {
			duration = 0
		}
		attrs = append(attrs, slog.Int64("duration_ms", duration))
	}
	if validSessionID(w.sessionID) {
		attrs = append(attrs, slog.String("session_id", w.sessionID))
	}
	return attrs
}

func (w *worker) logTaskComplete(inboxID int64, result string) {
	if attrs := w.taskCompletionAttrs(inboxID, result); len(attrs) != 0 {
		w.log.LogAttrs(context.Background(), slog.LevelInfo, "task completed", attrs...)
	}
}

func (w *worker) lifecycleAttrs(event, reason, sessionID string) []slog.Attr {
	attrs := []slog.Attr{
		slog.String("event", event),
		slog.Int64("generation", w.binding.Generation),
		slog.String("reason", reason),
	}
	if validSessionID(sessionID) {
		attrs = append(attrs, slog.String("session_id", sessionID))
	}
	if w.client != nil {
		attrs = append(attrs, slog.Uint64("client_id", w.client.ID()))
	}
	return attrs
}

func (w *worker) logSessionEvent(event, reason, message, sessionID string) {
	w.log.LogAttrs(context.Background(), slog.LevelInfo, message, w.lifecycleAttrs(event, reason, sessionID)...)
}

func (w *worker) logRuntimeEvent(level slog.Level, event, reason, message, sessionID string) {
	w.log.LogAttrs(context.Background(), level, message, w.lifecycleAttrs(event, reason, sessionID)...)
}

func truncateUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// Split only as much input as needed to fill the allowed Telegram pages.
func splitTaskText(text string, maxParts int) ([]string, bool) {
	return splitTaskTextLimit(text, maxParts, telegram.MaxMessageUTF16)
}

func splitTaskTextLimit(text string, maxParts, limit int) ([]string, bool) {
	size := min(len(text), 64<<10)
	for {
		parts := telegram.SplitForTelegram(truncateUTF8(text, size), limit)
		if len(parts) > maxParts {
			return parts[:maxParts+1], true
		}
		if size == len(text) {
			return parts, false
		}
		size = min(len(text), size*2)
	}
}

func fitTaskReplyBudget(language i18n.Language, parts []string, finalNotice string, truncated bool) []string {
	truncationNotice := i18n.Text(language, i18n.Msg.ReplyTruncated)
	totalBytes := len(finalNotice)
	for _, part := range parts {
		totalBytes += len(part)
	}
	if totalBytes > maxFinalReplyBytes {
		truncated = true
	}
	maxTextParts := maxFinalReplyMessages
	if finalNotice != "" {
		maxTextParts--
	}
	if truncated {
		maxTextParts--
		totalBytes += len(truncationNotice)
	}
	for len(parts) > maxTextParts || totalBytes > maxFinalReplyBytes {
		last := len(parts) - 1
		totalBytes -= len(parts[last])
		parts = parts[:last]
	}
	if truncated {
		parts = append(parts, truncationNotice)
	}
	if finalNotice != "" {
		parts = append(parts, finalNotice)
	}
	return parts
}

func taskReplies(language i18n.Language, text, finalNotice string, truncated bool) []string {
	if finalNotice != "" && !truncated && len(text)+len(finalNotice)+2 <= maxFinalReplyBytes {
		combined := finalNotice
		if text != "" {
			combined = text + "\n\n" + finalNotice
		}
		parts, overflow := splitTaskText(combined, maxFinalReplyMessages)
		if !overflow {
			var totalBytes int
			for _, part := range parts {
				totalBytes += len(part)
			}
			if totalBytes <= maxFinalReplyBytes {
				return parts
			}
		}
	}
	budget := maxFinalReplyBytes - len(i18n.Text(language, i18n.Msg.ReplyTruncated)) - len(finalNotice)
	if len(text) > maxFinalReplyBytes-len(finalNotice) || truncated && len(text) > budget {
		text = truncateUTF8(text, budget)
		truncated = true
	}
	maxTextParts := maxFinalReplyMessages
	if finalNotice != "" {
		maxTextParts--
	}
	if truncated {
		maxTextParts--
	}
	parts, overflow := splitTaskText(text, maxTextParts)
	if overflow && !truncated {
		truncated = true
		maxTextParts--
	}
	if len(parts) > maxTextParts {
		parts = parts[:maxTextParts]
	}
	return fitTaskReplyBudget(language, parts, finalNotice, truncated)
}

func (w *worker) assistantBudgetExceeded() {
	if w.research.root {
		w.retireResearch(w.tr(i18n.Msg.AutoresearchOutputExceededBridgeResourceBudgetOutcomeUncertainWill))
		return
	}
	w.logRuntimeEvent(slog.LevelWarn, "assistant_output_overflow", "resource_limit", "assistant output exceeded bridge budget", w.sessionID)
	if w.steerFence.active {
		w.retireTaskRuntime(w.tr(i18n.Msg.AssistantOutputBudgetExceeded))
		return
	}
	w.clearQueue()
	w.retireTaskRuntime(w.tr(i18n.Msg.AssistantOutputBudgetExceededSessionKept))
}

func (w *worker) resetAssistantResult() {
	w.lastAssistant = nil
	w.stream.Reset()
	w.assistantDelivery = assistantDelivery{}
}

func (w *worker) finish() {
	w.finishResult(false)
}

func (w *worker) finishResult(localOnly bool) {
	defer w.beginConsumerPhase("result", "finish").end()
	w.stopTyping()
	w.resetIdleProbe()
	w.clearAwaitingContinuation()
	// Progress state is finalized only after the durable result transaction.
	if w.active != 0 {
		taskID := w.active
		target := w.assistantDelivery.statusOutboxID
		if target == 0 && w.research.root && w.replyStatus.roundStatusOutboxID != 0 {
			target = w.replyStatus.roundStatusOutboxID
		}
		if !w.replyStatus.prepared {
			fields := compactFields(w.b.language(), statusState{}, w.finalReplyMetrics(false), false, false)
			w.prepareReplyStatus(false, fields, false)
		}
		header := w.replyStatus.header
		parts, truncated := w.boundedAssistantRepliesWithHeader(w.stream.String(), header)
		hasBody := assistantReplyHasBody(parts, truncated)
		if hasBody {
			target = 0
		} else if target == 0 {
			header = ""
		}
		target, err := w.completeAssistantResult(taskID, target, header, parts, truncated, hasBody)
		if err != nil {
			if w.ctx.Err() == nil {
				w.b.storeLog.Error("final result commit failed", "event", "final_commit_failed")
				w.b.fail(err)
				w.cancel()
			}
			return
		}
		if !localOnly && w.activeInputKind == queuedPrompt && !w.research.root && w.b.cfg.AutoSessionName && w.binding.AutoSessionNamePending {
			w.autoSessionNameReady = true
		}
		if localOnly && !w.hasAssistantBody() {
			if !w.retirePreview(0, 0, 0) {
				return
			}
		}
		if w.research.root {
			w.restoreResearchSub2apiUsage()
		}
		w.providerUsage.target = target
		w.providerUsage.targetProvider = w.replyStatus.provider
		if w.sub2api.inbox == taskID && (!w.research.root || w.sub2api.target == target) {
			w.sub2api.target = target
			w.sub2api.provider = w.replyStatus.provider
		}
		w.cancelHostRequests()
		w.logTaskComplete(taskID, "done")
		w.clearTask()
		w.clearTaskConfirmations()
		w.cleanupCompletedProgress(taskID)
	} else if w.stream.Len() != 0 {
		for _, part := range taskReplies(w.b.language(), w.stream.String(), "", false) {
			w.say(part)
		}
	}
	w.resetAssistantResult()
	w.finishProgressWhenReady()
}

func (w *worker) finishUncertain(notice string) bool {
	return w.finishIncomplete("uncertain", notice)
}

func (w *worker) finishCancelled(notice string) bool {
	if w.askCancelReceipt {
		notice = ""
	}
	return w.finishIncomplete("cancelled", notice)
}

func (w *worker) finishIncomplete(state, notice string) bool {
	defer w.beginConsumerPhase("store", "finish_incomplete").end()
	w.stopTyping()
	w.resetIdleProbe()
	w.clearAwaitingContinuation()
	if w.active == 0 {
		w.resetAssistantResult()
		return false
	}
	taskID := w.active
	uiOnly := state == "cancelled" && notice == "" && !w.hasAssistantBody()
	retirement := w.previewRetirement
	if uiOnly && retirement != nil {
		retirement.mu.Lock()
	}
	var err error
	switch state {
	case "uncertain":
		err = w.b.db.CompleteInboxUncertainWithReplies(w.ctx, taskID, w.key.chat, w.key.thread, w.remainingAssistantReplies(notice))
	case "cancelled":
		if uiOnly {
			err = w.b.db.CompleteInboxCancelledWithUIReceipt(w.ctx, taskID, w.key.chat, w.key.thread)
		} else {
			err = w.b.db.CompleteInboxCancelledWithReplies(w.ctx, taskID, w.key.chat, w.key.thread, w.remainingAssistantReplies(notice))
		}
	default:
		panic("invalid terminal state")
	}
	if uiOnly && retirement != nil {
		if err == nil {
			retirement.retired = true
			retirement.firstID = 0
			retirement.parts = 0
		}
		retirement.mu.Unlock()
	}
	if err != nil {
		if w.ctx.Err() == nil {
			w.b.storeLog.Error("incomplete result commit failed", "event", "final_commit_failed")
			w.b.fail(err)
			w.cancel()
		}
		return false
	}
	if uiOnly {
		w.rotatePreview(0)
	}
	w.cancelHostRequests()
	w.logTaskComplete(taskID, state)
	w.clearTask()
	w.resetAssistantResult()
	w.clearTaskConfirmations()
	w.cleanupCompletedProgress(taskID)
	w.finishProgressWhenReady()
	return true
}

func lastAssistant(messages []message) (message, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return messages[i], true
		}
	}
	return message{}, false
}

func assistantText(m message) string {
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(m.Content, &blocks) != nil {
		return ""
	}
	var texts []string
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func assistantTerminalState(m message) terminalResult {
	switch m.StopReason {
	case "aborted":
		return terminalCancelled
	case "error", "length":
		return terminalUncertain
	}
	if m.ErrorMessage != "" || m.ErrorClassificationMessage != "" || m.ErrorStatus != 0 {
		return terminalUncertain
	}
	return terminalDone
}

func (w *worker) terminalState(e rpcEvent) terminalResult {
	if m, ok := lastAssistant(e.Messages); ok {
		return assistantTerminalState(m)
	}
	if w.lastAssistant != nil {
		return assistantTerminalState(message{
			Role:                       "assistant",
			StopReason:                 w.lastAssistant.StopReason,
			ErrorMessage:               w.lastAssistant.ErrorMessage,
			ErrorClassificationMessage: w.lastAssistant.ErrorClassificationMessage,
			ErrorStatus:                w.lastAssistant.ErrorStatus,
		})
	}
	return terminalDone
}

func isRateLimitedError(errorMessage string) bool {
	normalized := strings.ToLower(strings.NewReplacer("_", " ", "-", " ").Replace(errorMessage))
	if strings.Contains(normalized, "rate limit") || strings.Contains(normalized, "too many requests") {
		return true
	}
	for _, token := range strings.FieldsFunc(normalized, func(r rune) bool {
		return !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z'))
	}) {
		if token == "429" {
			return true
		}
	}
	return false
}

const terminalFailureCredentialKeyPattern = `(?:authorization|api[_ -]?(?:key|token)|access[_ -]?token|refresh[_ -]?token|token|password|secret|client[_ -]?secret)`

var (
	terminalFailureDoubleQuotedCredentialPattern = regexp.MustCompile(`(?i)(["']?` + terminalFailureCredentialKeyPattern + `["']?\s*[:=]\s*")((?:\\.|[^"\\])*)(")`)
	terminalFailureSingleQuotedCredentialPattern = regexp.MustCompile(`(?i)(["']?` + terminalFailureCredentialKeyPattern + `["']?\s*[:=]\s*')((?:\\.|[^'\\])*)(')`)
	terminalFailureCredentialPattern             = regexp.MustCompile(`(?i)(["']?` + terminalFailureCredentialKeyPattern + `["']?\s*[:=]\s*)((?:Bearer|Basic|Token|ApiKey)\s+)?([^\s,;}\]"']+)`)
	terminalFailureIDPattern                     = regexp.MustCompile(`(?i)\b((?:request|trace|correlation)[_-]?id)\b\s*[:=]\s*[^\s,;]+`)
	terminalFailureURLPattern                    = regexp.MustCompile(`(?i)\b(?:https?|wss?)://[^\s]+`)
	terminalFailureUnixPathPattern               = regexp.MustCompile(`(^|[\s(:])/(?:[^\s/,;]+/)+[^\s/,;]+`)
	terminalFailureWindowsPathPattern            = regexp.MustCompile(`(?i)\b[A-Z]:\\(?:[^\s\\]+\\)*[^\s,;]+`)
	terminalFailureSecretMarkerPattern           = regexp.MustCompile(`(?i)\bsecret\b`)
)

func containsUnkeyedSecretMarker(detail string) bool {
	for _, match := range terminalFailureSecretMarkerPattern.FindAllStringIndex(detail, -1) {
		suffix := strings.TrimLeft(detail[match[1]:], "\"' \t\r\n")
		if len(suffix) > 0 && (suffix[0] == ':' || suffix[0] == '=') {
			continue
		}
		return true
	}
	return false
}

func terminalFailureDetail(raw string) string {
	detail := menuText(raw, 512)
	if detail == "" {
		return ""
	}
	detail = terminalFailureDoubleQuotedCredentialPattern.ReplaceAllString(detail, "$1[redacted]$3")
	detail = terminalFailureSingleQuotedCredentialPattern.ReplaceAllString(detail, "$1[redacted]$3")
	detail = terminalFailureCredentialPattern.ReplaceAllString(detail, "$1$2[redacted]")
	if containsUnkeyedSecretMarker(detail) {
		return ""
	}
	detail = terminalFailureIDPattern.ReplaceAllString(detail, "$1=[redacted]")
	detail = terminalFailureURLPattern.ReplaceAllString(detail, "[redacted URL]")
	detail = terminalFailureUnixPathPattern.ReplaceAllString(detail, "$1[redacted path]")
	detail = terminalFailureWindowsPathPattern.ReplaceAllString(detail, "[redacted path]")
	return menuText(detail, 512)
}

func (w *worker) terminalFailureNotice(e rpcEvent) string {
	m := message{}
	if assistant, ok := lastAssistant(e.Messages); ok {
		m = assistant
	} else if w.lastAssistant != nil {
		m = message{
			Role:                       "assistant",
			StopReason:                 w.lastAssistant.StopReason,
			ErrorMessage:               w.lastAssistant.ErrorMessage,
			ErrorClassificationMessage: w.lastAssistant.ErrorClassificationMessage,
			ErrorStatus:                w.lastAssistant.ErrorStatus,
		}
	}
	if m.StopReason == "length" {
		return w.tr(i18n.Msg.OmpOutputLimitReached)
	}
	classification := m.ErrorClassificationMessage
	if classification == "" {
		classification = m.ErrorMessage
	}
	if m.ErrorStatus == http.StatusTooManyRequests || isRateLimitedError(classification) {
		return w.tr(i18n.Msg.OmpReportedTaskRateLimitedModelProviderTaskOutcome)
	}
	if detail := terminalFailureDetail(m.ErrorMessage); detail != "" {
		return w.tr(i18n.Msg.OmpReportedTaskFailedBeforeProducingConfirmedResultReason, detail)
	}
	return w.tr(i18n.Msg.OmpReportedTaskFailedBeforeProducingConfirmedResultTask)
}

func (w *worker) finishTerminal(e rpcEvent) {
	switch w.terminalState(e) {
	case terminalUncertain:
		w.finishUncertain(w.terminalFailureNotice(e))
	case terminalCancelled:
		w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion))
	case terminalDone:
		if !w.hasAssistantBody() {
			w.finishUncertain(w.tr(i18n.Msg.OmpEndedWithoutConfirmedTextResultTaskOutcomeUncertain))
			return
		}
		w.finishReplyWithStatus(false)
	}
}

// Empty terminal tails still need cleanup when their earlier bodies are sent.
// An in-flight preview is reconciled after its actual message identity arrives.
func (w *worker) cleanupCompletedProgress(taskID int64) {
	if taskID == 0 || w.ctx == nil || w.b == nil || w.b.db == nil || w.b.tg == nil {
		return
	}
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		w.b.cleanupDeliveredProgress(w.ctx, taskID)
	}()
}

func (w *worker) finishProgressWhenReady() {
	if w.previewBusy {
		w.finishing = true
		return
	}
	w.finishPreview()
}

func (w *worker) finishPreview() {
	w.rotatePreview(0)
	w.finishing = false
	w.progress = progressState{}
	// Delivery reconciliation clears persisted progress identities after success.
}

func (w *worker) rotatePreview(replyTo int64) {
	if w.previewCancel != nil {
		// Initial sends must return their message identity for later cleanup.
		if w.previewID != 0 {
			w.previewCancel()
		}
		w.previewCancel = nil
	}
	w.progress.Thinking = thinkingPreview{}
	w.previewEpoch++
	w.previewBusy = false
	w.previewID = 0
	w.previewReplyTo = replyTo
	w.lastPreview = ""
	w.previewRetirement = nil
	w.previewStopToken = ""
	w.progressSuppressed = false
}

func (w *worker) supersedePreview(replyTo int64) {
	w.retirePreview(replyTo, 0, 0)
}

func (w *worker) retirePreview(replyTo, firstID int64, parts int) bool {
	retirement := w.previewRetirement
	if retirement != nil {
		retirement.mu.Lock()
		defer retirement.mu.Unlock()
	}
	if err := w.b.db.RetireProgressMessages(w.active, 0, firstID, parts); err != nil {
		w.b.fail(err)
		w.cancel()
		return false
	}
	if retirement != nil {
		retirement.retired = true
		retirement.firstID = firstID
		retirement.parts = parts
	}
	w.rotatePreview(replyTo)
	w.cleanupCompletedProgress(w.active)
	return true
}

func (w *worker) drainPreviewResults() {
	for {
		select {
		case result := <-w.btw.preview:
			w.recordProgressMessage(result.previewResult)
			w.b.cleanupDeliveredProgress(context.Background(), result.taskID)
		case result := <-w.previewResult:
			w.recordProgressMessage(result)
			w.b.cleanupDeliveredProgress(context.Background(), result.taskID)
		default:
			return
		}
	}
}

// Buffer events until the prompt response unless OMP is awaiting a UI reply.
// Only the reader knows whether a response has already preceded the dialog.
func (w *worker) ingestEvent(raw []byte) {
	p := w.pendingSubmission
	if p == nil {
		w.event(raw)
		return
	}
	interactive, held := w.holdPendingEvent(p, raw)
	if !held {
		w.failPendingSubmission()
		return
	}
	if !interactive {
		return
	}
	// A response may already be on the wire even though its operation result
	// has not won the worker's select. Let that result classify the prefix.
	_, acknowledged := p.cutoff.Sequence()
	if acknowledged {
		return
	}
	if p.stopRequested || w.controlOp == controlAbort {
		w.retireTaskRuntime(w.tr(i18n.Msg.AbortOutcomeUncertainActiveTaskWillNotReplayedAutomatically))
		return
	}
	if p.ackTimer != nil {
		p.ackTimer.Stop()
	}
	w.drainPromptEvents(p, w.rpcEventsConsumed+uint64(len(p.held)))
}

func (w *worker) drainPromptEvents(p *pendingSubmission, through uint64) {
	client := w.client
	for _, raw := range p.held {
		w.processEvent(raw, w.rpcEventsConsumed < through)
		if w.client != client {
			return
		}
	}
	p.held = nil
	p.heldBytes = 0
}

// Only an interactive request can require a reply before admission. A native
// cancel withdraws its target; it is not a rejection of the entire prompt.
func (w *worker) holdPendingEvent(p *pendingSubmission, raw []byte) (interactive, held bool) {
	if w.nativeHelp.cancel != nil {
		w.cancelStaleNativeHelp(w.client.CommandCatalog())
	}
	held = p.hold(raw)
	goalMutation := w.steerFence.goal != nil && w.steerFence.run == nil
	if !held || goalMutation {
		// Goal mutations have their own activation boundary in goalStarted.
		return false, held
	}
	var header struct{ Type, Method string }
	err := json.Unmarshal(raw, &header)
	if err != nil || header.Type != "extension_ui_request" {
		return false, true
	}
	if header.Method == "cancel" {
		return p.uiObserved, true
	}
	if !goalInteractiveUI(header.Method) {
		return false, true
	}
	// Never present a dialog already queued before this prompt's writer gate
	// as a request from the newly submitted task.
	first := p.firstEvent.Load()
	if first == 0 || w.rpcEventsConsumed+uint64(len(p.held)) < first {
		return false, false
	}
	p.uiObserved = true
	return true, true
}

func (w *worker) event(raw []byte) {
	w.processEvent(raw, false)
}

func (w *worker) beginOwnedAgentTurn() {
	w.askCancelReceipt = false
	w.reviewCancelled = false
	w.uiSelection = nativeSelectionReceipt{}
	w.activeInputKind = queuedPrompt
	w.clearAwaitingContinuation()
	w.busy = true
	w.progress.ActiveTools = make(map[string]progressTool)
	w.lastAssistant = nil
	w.assistantDelivery.messages = 0
}

func (w *worker) processEvent(raw []byte, beforeAck bool) {
	w.rpcEventsConsumed++
	defer w.beginConsumerPhase("rpc_event", "event").end()
	var e rpcEvent
	decodeErr := json.Unmarshal(raw, &e)
	// Only positively identified side frames can bypass main-task activity.
	// A failed decode can still populate Type and must invalidate idle evidence.
	if decodeErr == nil {
		if e.Type == "paused_changed" {
			w.pauseEvent(raw)
			return
		}
		tanFrame := w.tanEvent(e, raw)
		if tanFrame {
			return
		}
		switch e.Type {
		case "btw_delta", "btw_record":
			w.btwEvent(raw)
			return
		case "notice":
			var notice struct{ Source string }
			err := json.Unmarshal(raw, &notice)
			if err == nil && notice.Source == "btw-history" {
				w.say(w.tr(i18n.Msg.BtwSaveFailed))
				return
			}
		}
	}
	w.cancelArgsApply(true)
	w.touchActivity()
	if decodeErr != nil {
		w.statusReleaseClientID = 0
		return
	}
	if e.Type == "agent_start" {
		w.rpcLastAgentStart = w.rpcEventsConsumed
	}
	if goal := w.steerFence.goal; goal != nil && (!beforeAck || e.Type == "prompt_result") {
		owned := w.goalOwnsEvent(goal, e)
		if !owned {
			return
		}
	}
	if c := w.goalCommand; c != nil && e.Type == "goal_updated" {
		c.observeGoalUpdate(e.Goal, w.rpcEventsConsumed)
	}
	if w.captureSub2apiRequest(e, beforeAck || w.externalTurn) {
		return
	}
	if w.migrationLocked() {
		if e.Type == "agent_start" || e.Type == "tool_execution_start" || e.Type == "host_tool_call" {
			w.cancelMigration("unexpected_activity", true)
		}
		return
	}
	if w.planReview != nil {
		var handled bool
		beforeAck, handled = w.planReviewEvent(e, raw, beforeAck)
		if handled {
			return
		}
	}
	// Only uncorrelated turn events use the wire boundary. Native command
	// output and request-correlated prompt_result can precede the ACK.
	if beforeAck || w.externalTurn {
		rejected := w.rejectForeignPlan(e)
		if rejected {
			return
		}
		handled := w.externalTurnEvent(e, beforeAck)
		if handled {
			return
		}
	}
	if w.replyStatusEvent(e) {
		return
	}
	if run := w.steerFence.run; run != nil {
		if !w.goalSessionCurrent(run.session, run.epoch) {
			w.retireTaskRuntime(w.tr(i18n.Msg.NativeRunFailed))
			return
		}
		if run.op == "loop" && !run.started && w.controlOp != controlAbort && w.rootDropped(e) {
			w.retireTaskRuntime(w.tr(i18n.Msg.NativeRunFailed))
			return
		}
	}
	if assistantContinuationEvent(e) && !w.flushStagedAssistant() {
		return
	}
	if w.statusReleaseClientID != 0 {
		switch e.Type {
		case "available_commands_update", "session_info_update", "advisor_cost_changed":
		case "extension_ui_request":
			// Startup widget updates do not wait for a native UI response.
			if e.Method != "setWidget" {
				w.statusReleaseClientID = 0
			}
		default:
			w.statusReleaseClientID = 0
		}
		if w.statusReleaseClientID != 0 && (w.client == nil || w.client.CommandCatalog().SessionID != w.binding.SessionID) {
			w.statusReleaseClientID = 0
		}
	}
	w.logLifecycle(e)
	if w.researchControlEvent(e) {
		return
	}
	if w.b.cfg.ShowThinking && !w.b.cfg.ProgressMessagesDisabled() && w.taskRunning() {
		w.updateThinkingPreview(e)
	}
	switch e.Type {
	case "advisor_reviewing_changed":
		if !beforeAck && !w.externalTurn {
			w.updateAdvisorProgress(raw)
		}
	case "command_output":
		w.nativeCommandOutput(e.Text)
	case "thinking_level_changed":
		w.configuredThinking = configuredThinkingEvent(e)
	case "available_commands_update":
		w.commandCatalogUpdated()
	case "session_info_update":
		w.uiSelection = nativeSelectionReceipt{}
		if w.ask != nil && !w.askScope(w.ask) {
			w.endAsk(false)
		}
		w.progressNativeSessionChanged()
		// The reader invalidates the catalog before publishing session changes.
		w.syncCommandMenu()
		if client, ok := w.runtimeClient(); ok && client.CommandCatalog().State == omp.CatalogUnknown {
			w.refreshCommandCatalog(client)
		}
	case "host_tool_call":
		w.askCancelReceipt = false
		w.renameProgressTool(e.ToolCallID, e.ToolName)
		w.recordProgressToolPayload(e.ToolCallID, e.Type, raw)
		w.hostSend(e)
	case "host_tool_cancel":
		if cancel, ok := w.hostRequests[e.TargetID]; ok {
			cancel()
			delete(w.hostRequests, e.TargetID)
			delete(w.hostDeferred, e.TargetID)
		}
	case "tool_execution_start":
		w.askCancelReceipt = false
		w.startProgressTool(e.ToolCallID, e.ToolName)
		w.recordProgressToolPayload(e.ToolCallID, e.Type, raw)
	case "tool_execution_update":
		w.recordProgressToolPayload(e.ToolCallID, e.Type, raw)
	case "tool_execution_end":
		w.finishBatchTool(e, raw)
		if e.ToolName == "goal" && !e.IsError && w.progress.ActiveTools[e.ToolCallID].Name == "goal" {
			w.adoptToolGoal(raw)
		}
		if e.ToolName == "todo" && !e.IsError {
			w.updateTodoProgress(e.Type, raw)
		}
		w.recordProgressToolPayload(e.ToolCallID, e.Type, raw)
		w.endProgressTool(e.ToolCallID, e.IsError)
	case "todo_updated", "todo_auto_clear":
		if !beforeAck && !w.externalTurn {
			w.updateTodoProgress(e.Type, raw)
		}
	case "message_start":
		w.uiSelection = nativeSelectionReceipt{}
	case "message_update":
		if w.research.root && !w.research.roundOpen {
			return
		}
		if e.AssistantMessageEvent.Type == "text_delta" && e.AssistantMessageEvent.Delta != "" {
			w.askCancelReceipt = false
			delta := e.AssistantMessageEvent.Delta
			if len(delta) > maxAssistantOutputBytes-w.assistantDelivery.bytes-w.stream.Len() {
				w.assistantBudgetExceeded()
				return
			}
			w.stream.WriteString(delta)
		}
	case "auto_compaction_start":
		w.compacting = true
	case "auto_compaction_end":
		w.compacting = false
		if !w.externalTurn && w.busyRetryID == 0 {
			// The end event supersedes any outstanding compaction-only probe.
			w.resetBusyRetry()
		}
	case "auto_retry_start":
		w.progress.Retrying = true
	case "auto_retry_end":
		w.progress.Retrying = false
	case "agent_start":
		if w.research.root || !w.taskActive() {
			w.resetSub2apiUsage()
		}
		if w.research.root {
			w.invalidateResearchSettlement()
			w.research.roundOpen = true
			w.research.notices = 0
		}
		w.newSteeredRun()
		if run := w.steerFence.run; run != nil {
			run.started = true
		}
		if goal := w.steerFence.goal; goal != nil {
			goal.started = true
		}
		if !w.taskActive() {
			w.askCancelReceipt = false
			w.reviewCancelled = false
			w.uiSelection = nativeSelectionReceipt{}
			if !w.research.root {
				w.beginExternalTurn()
				w.resetAssistantResult()
			}
			return
		}
		w.beginOwnedAgentTurn()
		if w.research.root {
			w.assistantDelivery = assistantDelivery{}
		}
		w.routeDeferredResearchToggle()
	case "message_end":
		if w.research.root && !w.research.roundOpen {
			return
		}
		var m message
		if json.Unmarshal(e.Message, &m) == nil {
			if m.Role == "toolResult" {
				w.updateTodoProgress(e.Type, e.Message)
			}
			if !m.schemaFailed() {
				w.recordHostBatch(m)
			}
			accepted := w.acceptAssistantMessage(m, true, false)
			if !accepted {
				return
			}
			w.assistantDelivery.messages++
		}
	case "agent_end":
		if !w.reconcileAssistantMessages(e) {
			return
		}
		// Native schema recovery pauses the run, not the Telegram task. Do
		// not start settlement or close a research round between attempts.
		if e.IsTerminal != nil && !*e.IsTerminal && w.lastAssistant != nil && w.lastAssistant.SchemaFailed {
			w.awaitTaskContinuation()
			return
		}
		if w.research.root {
			terminal := w.terminalState(e)
			w.flushResearchRound(e)
			if terminal != terminalDone {
				w.retireResearch(w.tr(i18n.Msg.AutoresearchEndedInterruptedFailedRoundWillNotReplayedAutomatically))
			}
			return
		}
		if w.steerFence.goal != nil || w.loopRunning() {
			if e.IsTerminal != nil && !*e.IsTerminal && !w.queueYieldedAssistantTail(e) {
				return
			}
			w.awaitTaskContinuation()
			w.deferSteeredTerminal(e)
			return
		}
		if e.IsTerminal != nil && !*e.IsTerminal {
			if !w.queueYieldedAssistantTail(e) {
				return
			}
			w.awaitTaskContinuation()
			return
		}
		w.clearAwaitingContinuation()
		if w.steerFence.active {
			w.deferSteeredTerminal(e)
			return
		}
		w.finishTerminal(e)
	case "prompt_result":
		if w.steerResult(e) {
			w.probeResearchSettlement()
			return
		}
		if e.ID != "" && e.ID != w.rootRequestID {
			return
		}
		if w.researchLocalResult(e) {
			return
		}
		if w.research.root {
			if e.Status == "aborted" || e.Status == "error" {
				w.retireResearch(w.tr(i18n.Msg.AutoresearchInterruptedFailedOutcomeUncertainWillNotReplayedAutomatically))
			}
			return
		}
		if w.steerFence.active {
			if e.AgentInvoked != nil && !*e.AgentInvoked {
				if w.steerFence.run != nil {
					w.retireTaskRuntime(w.tr(i18n.Msg.NativeRunFailed))
					return
				}
				w.deferSteeredTerminal(e)
			}
			return
		}
		if e.AgentInvoked != nil && !*e.AgentInvoked {
			if w.reviewCancelled && e.ID == w.rootRequestID && (e.Status == "completed" || e.Status == "aborted") {
				w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion))
				return
			}
			if w.activeInputKind == queuedNativeCommand {
				switch e.Status {
				case "completed":
					w.finishLocalCommandSubmission()
				case "aborted":
					w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion))
				case "error":
					w.finishUncertain(w.tr(i18n.Msg.NativeCommandFailedBeforeProducingConfirmedResultTaskOutcome))
				default:
					w.finishUncertain(w.tr(i18n.Msg.NativeCommandCompletionCouldNotConfirmedTaskOutcomeUncertain))
				}
				return
			}
			w.finishTerminal(e)
		}
	case "loop_updated":
		if w.loopRunning() && w.steerFence.terminalSeen {
			w.refreshLoopProbe()
		}
	case "session_settled":
		if w.loopRunning() {
			w.refreshLoopProbe()
		}
		w.invalidateResearchSettlement()
		w.probeResearchSettlement()
		if w.steerFence.goal != nil && w.steerFence.probeCancel != nil {
			// The one-shot notification can overtake an older busy snapshot.
			// Only a fresh read may establish settlement.
			w.steerFence.revision++
			w.cancelSteerProbe()
		}
		w.probeSteeredQuiescence()
	case "response":
		if !e.Success {
			w.clearQueue()
			w.retireTaskRuntime(w.tr(i18n.Msg.OmpRequestFailedTaskOutcomeUncertainWillNotReplayed))
		}
	case "extension_ui_request":
		if w.researchNotify(e) {
			return
		}
		if w.externalTurn && w.taskActive() && goalInteractiveUI(e.Method) {
			w.failPendingSubmission()
			return
		}
		w.ui(e)
		if goalInteractiveUI(e.Method) {
			w.invalidateGoalSettlementForUI()
		}
	}
}
func (w *worker) typing() {
	// Only "off" suppresses typing actions; "typing-only" keeps them while
	// hiding progress messages, so this gate intentionally does not use
	// ProgressMessagesDisabled().
	if w.pause.active() || w.b.cfg.ProgressMode == "off" || w.replyStatus.pending != nil {
		return
	}
	preparing := len(w.queue) > 0 && w.queue[0].preparing
	if w.externalTurn && !w.taskActive() && !preparing {
		return
	}
	if (!w.taskOrSessionBusy() && !preparing) || time.Since(w.lastTyping) < 5*time.Second {
		return
	}
	w.stopTyping()
	w.lastTyping = time.Now()
	ctx, cancel := context.WithTimeout(w.ctx, 4*time.Second)
	w.typingCancel = cancel
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		_ = w.b.tg.Typing(ctx, w.key.chat, w.key.thread)
	}()
}

func clipUTF16(s string, limit int) string {
	if parts := split(s, limit); len(parts) > 0 {
		return parts[0]
	}
	return ""
}

func utf16Length(s string) int {
	units := 0
	for _, r := range s {
		size := utf16.RuneLen(r)
		if size < 0 {
			size = 1
		}
		units += size
	}
	return units
}

func (w *worker) startProgressTool(id, name string) {
	if id == "" || name == "" {
		return
	}
	if w.progress.ActiveTools == nil {
		w.progress.ActiveTools = make(map[string]progressTool)
	}
	w.progress.ActiveTools[id] = progressTool{ID: id, Name: clipUTF16(name, maxToolNameUnits), StartedAt: time.Now()}
}

func progressToolPayload(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	units, cut := 0, 0
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		units += utf16.RuneLen(r)
		if units > maxToolDetailUnits {
			return string(raw[:cut]) + "…"
		}
		i += size
		if units < maxToolDetailUnits {
			cut = i
		}
	}
	return string(raw)
}

type progressPayloadField string

func (p *progressPayloadField) UnmarshalJSON(data []byte) error {
	*p = progressPayloadField(progressToolPayload(data))
	return nil
}

func (w *worker) recordProgressToolPayload(id, eventType string, raw []byte) {
	if w.b == nil || w.b.cfg.ProgressMode != "verbose" {
		return
	}
	tool, ok := w.progress.ActiveTools[id]
	if !ok {
		return
	}
	var payload struct {
		Args          progressPayloadField `json:"args"`
		Arguments     progressPayloadField `json:"arguments"`
		PartialResult progressPayloadField `json:"partialResult"`
		Result        progressPayloadField `json:"result"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	switch eventType {
	case "tool_execution_start", "host_tool_call":
		args := payload.Args
		if args == "" {
			args = payload.Arguments
		}
		if args != "" {
			tool.Args = string(args)
		}
	case "tool_execution_update":
		if payload.PartialResult != "" {
			tool.Detail = string(payload.PartialResult)
			tool.DetailKind = i18n.Msg.Update
		}
	case "tool_execution_end":
		if payload.Result != "" {
			tool.Detail = string(payload.Result)
			tool.DetailKind = i18n.Msg.Result
		}
	}
	w.progress.ActiveTools[id] = tool
}

func (w *worker) renameProgressTool(id, name string) bool {
	if id == "" || name == "" {
		return false
	}
	tool, ok := w.progress.ActiveTools[id]
	if !ok {
		return false
	}
	tool.Name = clipUTF16(name, maxToolNameUnits)
	w.progress.ActiveTools[id] = tool
	return true
}

func (w *worker) progressRecentToolsLimit() int {
	if w.b == nil || w.b.cfg.ProgressRecentTools == 0 {
		return config.DefaultProgressRecentTools
	}
	return w.b.cfg.ProgressRecentTools
}

func (w *worker) endProgressTool(id string, failed bool) {
	tool, ok := w.progress.ActiveTools[id]
	if !ok {
		return
	}
	delete(w.progress.ActiveTools, id)
	if w.b == nil || w.b.cfg.ProgressMode != "verbose" {
		return
	}
	result := progressToolResult{Name: tool.Name, Args: tool.Args, Detail: tool.Detail, DetailKind: tool.DetailKind, Duration: time.Since(tool.StartedAt).Round(time.Second), Failed: failed}
	limit := w.progressRecentToolsLimit()
	if len(w.progress.RecentTools) < limit {
		w.progress.RecentTools = append(w.progress.RecentTools, result)
		return
	}
	w.progress.RecentTools[w.progress.EarlierTools%limit] = result
	w.progress.EarlierTools++
}

func sortedProgressTools(tools map[string]progressTool) []progressTool {
	out := make([]progressTool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func progressToolLine(language i18n.Language, tool progressTool) string {
	return i18n.Text(language, i18n.Msg.RunningTool, tool.Name)
}

func (w *worker) thinkingPreviewLimit() int {
	if w.b.cfg.ThinkingMaxLength == 0 {
		return config.DefaultThinkingMaxLength
	}
	return w.b.cfg.ThinkingMaxLength
}

func (w *worker) updateThinkingPreview(e rpcEvent) {
	switch e.Type {
	case "agent_start", "agent_end", "message_start", "message_end", "auto_retry_start", "tool_execution_start":
		w.progress.Thinking = thinkingPreview{}
	case "message_update":
		if w.research.root && !w.research.roundOpen {
			return
		}
		update := e.AssistantMessageEvent
		switch update.Type {
		case "thinking_start", "thinking_delta", "thinking_end":
			w.progress.Thinking = thinkingPreview{
				active:  update.Type != "thinking_end",
				summary: visibleThinkingSummary(e.Message, update.ContentIndex, w.thinkingPreviewLimit()),
			}
		case "start", "text_start", "text_delta", "toolcall_start":
			w.progress.Thinking = thinkingPreview{}
		}
	}
}

// Rebuild the current run from the full snapshot, not incremental deltas.
// Each block must independently identify a provider summary or status titles.
func visibleThinkingSummary(raw json.RawMessage, index *int, limit int) string {
	if index == nil || *index < 0 {
		return ""
	}
	var snapshot struct {
		Role    string
		Content []struct {
			Type     string
			Summary  bool
			Titles   bool
			Thinking string
		}
	}
	err := json.Unmarshal(raw, &snapshot)
	if err != nil || snapshot.Role != "assistant" || *index >= len(snapshot.Content) {
		return ""
	}
	remaining := limit
	var parts []string
	for i := *index; i >= 0 && remaining > 0; i-- {
		block := snapshot.Content[i]
		if block.Type != "thinking" {
			break
		}
		if !block.Summary && !block.Titles {
			continue
		}
		// Keep one newline between nonempty lines, including across blocks.
		text := strings.TrimSpace(block.Thinking)
		for text != "" && remaining > 0 {
			lineStart := strings.LastIndexAny(text, "\r\n") + 1
			line := strings.TrimSpace(text[lineStart:])
			start := len(line)
			for start > 0 {
				r, size := utf8.DecodeLastRuneInString(line[:start])
				remaining -= utf16.RuneLen(r)
				if remaining < 0 {
					break
				}
				start -= size
			}
			if remaining < 0 {
				// Only the newest line may be clipped. Drop older lines whole.
				if len(parts) == 0 {
					return strings.Clone(strings.TrimSpace(line[start:]))
				}
				break
			}
			parts = append(parts, line)
			remaining-- // Reserve the newline before the next older line.
			text = strings.TrimSpace(text[:lineStart])
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, "\n")
}

func (w *worker) progressStatus() string {
	switch {
	case w.pause.unknown:
		return w.tr(i18n.Pause.Unconfirmed)
	case w.pause.active():
		return w.tr(i18n.Pause.Paused)
	case w.progress.Retrying:
		return w.tr(i18n.Msg.RetryingAutomatically)
	case w.compacting:
		return w.tr(i18n.Msg.CompactingContext)
	case len(w.progress.ActiveTools) > 1:
		return w.tr(i18n.Msg.RunningTools)
	case len(w.progress.ActiveTools) == 1:
		return w.tr(i18n.Msg.ToolRunningPhase)
	case w.progress.Thinking.active:
		return w.tr(i18n.Msg.ThinkingPhase)
	case w.busy:
		return w.tr(i18n.Msg.Running)
	default:
		return ""
	}
}

func progressToolLiteral(detail string) string {
	if strings.ContainsRune(detail, '\n') {
		return literalBlock(detail)
	}
	marker := "`"
	for strings.Contains(detail, marker) {
		marker += "`"
	}
	return marker + detail + marker
}

func appendProgressToolDetail(lines []string, label, detail string, budget *int) []string {
	if detail == "" || *budget == 0 {
		return lines
	}
	limit := min(*budget, maxToolDetailUnits)
	visible := clipUTF16(detail, limit)
	line := "  " + label + ": " + progressToolLiteral(visible)
	cost := utf16Length(line) + 1
	if cost > *budget {
		return lines
	}
	*budget -= cost
	return append(lines, line)
}

func (w *worker) renderProgress() string {
	if !w.taskRunning() {
		return ""
	}
	nativeStatus := w.progressNativeStatus()
	// Defer spacing until the next nonempty section so empty groups leave no gaps.
	const groupBreak = "\n\n"
	var text strings.Builder
	separator := ""
	startGroup := func() {
		if text.Len() > 0 {
			separator = groupBreak
		}
	}
	appendSection := func(section string) {
		if section == "" {
			return
		}
		text.WriteString(separator)
		text.WriteString(section)
		separator = "\n"
	}
	appendSection(w.renderStatusBar("progress", w.progressStatusFields()))
	status := w.progressStatus()
	if status != "" {
		appendSection(w.tr(i18n.Msg.StatusValue, status))
	}
	appendSection(w.renderAdvisorProgress())
	// Budget thinking and running tools first, but display TODO above both.
	detailBudget := max(0, maxToolDetailsUnits-utf16Length(nativeStatus))
	var thinking, tools string
	if w.progress.Thinking.summary != "" {
		thinking = w.tr(i18n.Msg.ThinkingSummary) + "\n" + telegram.TailForTelegram(w.progress.Thinking.summary, w.thinkingPreviewLimit())
		detailBudget = max(0, detailBudget-utf16Length(thinking)-len(groupBreak))
	}
	verbose := w.b != nil && w.b.cfg.ProgressMode == "verbose"
	active := sortedProgressTools(w.progress.ActiveTools)
	if len(active) > 0 {
		lines := []string{w.tr(i18n.Msg.Tools)}
		for i, tool := range active {
			if i == maxActiveTools {
				lines = append(lines, w.tr(i18n.Msg.More, len(active)-i))
				break
			}
			lines = append(lines, progressToolLine(w.b.language(), tool))
			if verbose {
				lines = appendProgressToolDetail(lines, w.tr(i18n.Msg.Args), tool.Args, &detailBudget)
				lines = appendProgressToolDetail(lines, w.tr(tool.DetailKind), tool.Detail, &detailBudget)
			}
		}
		tools = strings.Join(lines, "\n")
	}
	if w.progress.Todo.total != 0 {
		available := maxProgressUnits - utf16Length(text.String()) - len(separator)
		for _, section := range [...]string{thinking, tools} {
			if section != "" {
				available -= utf16Length(section) + len(groupBreak)
			}
		}
		section := w.renderTodoProgress(available)
		if section != "" {
			detailBudget = max(0, detailBudget-len(separator)-utf16Length(section))
			appendSection(section)
		}
	}
	startGroup()
	appendSection(thinking)
	startGroup()
	appendSection(tools)
	if verbose && len(w.progress.RecentTools) > 0 {
		rows := make([]string, 0, len(w.progress.RecentTools))
		rowUnits := 0
		for i := range w.progress.RecentTools {
			tool := w.progress.RecentTools[(w.progress.EarlierTools+i)%len(w.progress.RecentTools)]
			status := w.tr(i18n.Msg.Completed)
			if tool.Failed {
				status = w.tr(i18n.Msg.Failed)
			}
			lines := []string{w.tr(i18n.Msg.RecentToolOutcome, tool.Name, status, tool.Duration)}
			lines = appendProgressToolDetail(lines, w.tr(i18n.Msg.Args), tool.Args, &detailBudget)
			lines = appendProgressToolDetail(lines, w.tr(tool.DetailKind), tool.Detail, &detailBudget)
			row := strings.Join(lines, "\n")
			rows = append(rows, row)
			rowUnits += utf16Length(row) + 1
		}
		header := w.tr(i18n.Msg.RecentTools)
		available := maxProgressUnits - utf16Length(text.String()) - len(separator) - utf16Length(header)
		omitted := w.progress.EarlierTools
		first := 0
		omission := ""
		for {
			if omitted > 0 {
				omission = " " + w.tr(i18n.Msg.EarlierOmitted, omitted)
			}
			if rowUnits+utf16Length(omission) <= available || first == len(rows) {
				break
			}
			// Drop only the oldest complete rows; retained outcomes stay chronological.
			rowUnits -= utf16Length(rows[first]) + 1
			first++
			omitted++
		}
		if first < len(rows) {
			appendSection(header)
			text.WriteString(omission)
			for _, row := range rows[first:] {
				appendSection(row)
			}
		}
	}
	if w.stream.Len() != 0 {
		startGroup()
		header := w.tr(i18n.Msg.Output)
		available := min(maxPreviewUnits, maxProgressUnits-utf16Length(text.String())-len(separator)-utf16Length(header))
		if available > 0 {
			appendSection(header)
			text.WriteString(telegram.TailForTelegram(w.stream.String(), available))
		}
	}
	return text.String()
}

func (w *worker) newProgressStopToken() string {
	if w.owner == 0 {
		return ""
	}
	var data [12]byte
	if _, err := rand.Read(data[:]); err != nil {
		return ""
	}
	return fmt.Sprintf("stop-%d-%s", w.owner, hex.EncodeToString(data[:]))
}

func (w *worker) progressKeyboard(token string) *telegram.Keyboard {
	if token == "" || token == w.previewStopToken {
		token = w.previewStopToken
		c, ok := w.confirms[token]
		if !ok || c.action != "stop" || c.generation != w.binding.Generation || c.turn != w.turn || c.active != w.active {
			return nil
		}
	}
	return &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{{
		{Text: w.tr(i18n.Msg.Stop), CallbackData: token + ":0"},
		{Text: w.tr(i18n.Msg.FollowupButton), CallbackData: token + ":followup"},
		w.pauseButton(token),
	}}}
}

func progressStopTokenOwner(token string) (int64, bool) {
	raw, ok := strings.CutPrefix(token, "stop-")
	if !ok {
		return 0, false
	}
	owner, nonce, ok := strings.Cut(raw, "-")
	if !ok || len(nonce) != 24 {
		return 0, false
	}
	id, err := strconv.ParseInt(owner, 10, 64)
	return id, err == nil && id > 0
}

func (w *worker) deleteOrphanProgressMessage(messageID int64) {
	if messageID == 0 || w.b.tg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.b.tg.Delete(ctx, w.key.chat, messageID); err != nil {
		logTelegramFailure(w.b.telegramLog, slog.LevelWarn, "progress_cleanup_failed", "orphan progress message cleanup failed", err,
			slog.Int64("chat_id", w.key.chat), slog.Int64("message_id", messageID))
	}
}

func (w *worker) recordProgressMessage(result previewResult) {
	if !result.created || result.err != nil || result.id == 0 || result.taskID == 0 || w.b.db == nil {
		return
	}
	retirement := result.retirement
	if retirement != nil {
		retirement.mu.Lock()
		defer retirement.mu.Unlock()
	}
	if err := w.b.db.SetProgressMessage(result.taskID, w.key.chat, result.id); err != nil {
		w.b.storeLog.Error("progress message association failed", "event", "progress_message_write_failed", "inbox_id", result.taskID, "message_id", result.id)
		w.deleteOrphanProgressMessage(result.id)
		w.b.fail(err)
		return
	}
	if retirement != nil && retirement.retired {
		if err := w.b.db.RetireProgressMessages(result.taskID, result.id, retirement.firstID, retirement.parts); err != nil {
			w.b.fail(err)
		}
	}
}

func (w *worker) previewFinished(result previewResult) {
	defer w.beginConsumerPhase("result", "preview_finished").end()
	span := w.beginConsumerPhase("store", "record_progress_message")
	span.inboxID = result.taskID
	w.recordProgressMessage(result)
	span.end()
	if result.epoch != w.previewEpoch || result.generation != w.binding.Generation || result.turn != w.turn {
		if result.stopToken != "" {
			c, exists := w.confirms[result.stopToken]
			if exists && result.err == nil && c.active == w.active && c.turn == w.turn && c.generation == w.binding.Generation {
				c.messageID = result.id
				w.confirms[result.stopToken] = c
			} else {
				delete(w.confirms, result.stopToken)
			}
		}
		w.cleanupCompletedProgress(result.taskID)
		return
	}
	w.previewBusy = false
	if w.previewCancel != nil {
		w.previewCancel()
		w.previewCancel = nil
	}
	if result.taskID != w.active {
		w.cleanupCompletedProgress(result.taskID)
		if w.finishing {
			w.finishPreview()
		}
		if result.stopToken != "" {
			if c, ok := w.confirms[result.stopToken]; ok && c.action == "stop" && c.generation == result.generation && c.turn == result.turn {
				delete(w.confirms, result.stopToken)
				if w.previewStopToken == result.stopToken {
					w.previewStopToken = ""
				}
			}
			w.queueKeyboardCleanup(result.id)
		}
		return
	}
	if result.err == nil {
		w.previewID = result.id
		w.lastPreview = result.text
		w.lastPauseRevision = result.pauseRevision
	}
	if result.stopToken != "" {
		c, registered := w.confirms[result.stopToken]
		switch {
		case !registered || c.action != "stop" || c.generation != result.generation || c.turn != result.turn:
			// The token was consumed while Telegram accepted the initial send.
			w.queueKeyboardCleanup(result.id)
		case result.err != nil:
			delete(w.confirms, result.stopToken)
			if w.previewStopToken == result.stopToken {
				w.previewStopToken = ""
			}
		case w.taskRunning() && !w.finishing && c.active == w.active:
			c.messageID = result.id
			w.confirms[result.stopToken] = c
		default:
			delete(w.confirms, result.stopToken)
			if w.previewStopToken == result.stopToken {
				w.previewStopToken = ""
			}
			w.queueKeyboardCleanup(result.id)
		}
	}
	if result.err != nil && result.id == 0 {
		w.progressSuppressed = true
	}
	if w.finishing {
		w.finishPreview()
	}
}

func (w *worker) flushPreview() {
	w.refreshProgressNative(time.Now())
	if w.b.cfg.ProgressMessagesDisabled() || w.progressSuppressed || w.replyStatus.pending != nil {
		return
	}
	if w.previewID == 0 && time.Since(w.progress.StartedAt) < progressInitialDelay {
		return
	}
	snapshot := w.renderProgress()
	unchanged := snapshot == w.lastPreview && w.lastPauseRevision == w.pause.revision
	if w.finishing || snapshot == "" || w.previewBusy || unchanged {
		return
	}
	if w.previewID == 0 {
		span := w.beginConsumerPhase("store", "has_pending_outputs")
		pending, err := w.b.db.HasPendingOutputs(w.key.chat, w.key.thread)
		span.end()
		if err != nil {
			w.b.fail(err)
			w.cancel()
			return
		}
		if pending {
			return
		}
	}
	text := telegram.ClipConvertible(snapshot, telegram.MaxMessageUTF16)
	id := w.previewID
	creating := id == 0
	retirement := w.previewRetirement
	if creating {
		retirement = &previewRetirement{}
		w.previewRetirement = retirement
	}
	gen := w.binding.Generation
	turn := w.turn
	epoch := w.previewEpoch
	replyTo := w.activeReplyTo
	if w.previewReplyTo != 0 {
		replyTo = w.previewReplyTo
	}
	taskID := w.active
	stopToken := ""
	if id == 0 && w.taskRunning() && !w.finishing {
		stopToken = w.newProgressStopToken()
		if stopToken != "" {
			w.confirms[stopToken] = confirmation{action: "stop", generation: gen, active: w.active, turn: turn, user: w.owner}
			w.previewStopToken = stopToken
		}
	}
	keyboard := w.progressKeyboard(stopToken)
	pauseRevision := w.pause.revision
	w.previewBusy = true
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	w.previewCancel = cancel
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		var err error
		if id == 0 {
			var message telegram.Message
			message, err = w.b.tg.Send(ctx, w.key.chat, w.key.thread, text, telegram.SendOptions{ReplyToMessageID: replyTo, Keyboard: keyboard})
			if err == nil {
				id = message.MessageID
				w.b.previews.remember(w.key.chat, id)
			}
		} else {
			err = w.b.tg.Edit(ctx, w.key.chat, id, text, keyboard)
		}
		select {
		case w.previewResult <- previewResult{id: id, taskID: taskID, created: creating, text: snapshot, stopToken: stopToken, pauseRevision: pauseRevision, generation: gen, turn: turn, epoch: epoch, err: err, retirement: retirement}:
		case <-w.ctx.Done():
			result := previewResult{id: id, taskID: taskID, created: creating, err: err, retirement: retirement}
			w.recordProgressMessage(result)
			w.b.cleanupDeliveredProgress(context.Background(), taskID)
		}
	}()
}

func (w *worker) confirm(c confirmation, title string, options []string) {
	defer w.beginConsumerPhase("telegram", "confirm").end()
	if c.finalAction == nil {
		c.finalAction = w.finalAction
	}
	var parts []string
	if (c.action == "model" || c.action == "args") && len(c.uiPages) > 0 {
		parts = []string{title}
	} else if c.action == "binding_delete" {
		// Leave room for the localized choice on the last confirmation part.
		parts = telegram.SplitForTelegram(title, telegram.MaxMessageUTF16-256)
	} else {
		parts = split(title, 3800)
	}
	if len(parts) == 0 {
		title = w.tr(i18n.Msg.ConfirmationRequired)
	} else if c.action == "binding_delete" {
		title = parts[len(parts)-1]
	} else {
		title = parts[0]
	}
	c.uiTitle = title
	var data [12]byte
	if _, e := rand.Read(data[:]); e != nil {
		return
	}
	token := hex.EncodeToString(data[:])
	if c.action != "ui" {
		c.expires = time.Now().Add(2 * time.Minute)
	}
	c.generation = w.binding.Generation
	if c.action == "binding_delete" {
		c.generation = w.conversationGeneration()
	}
	if c.user == 0 {
		c.user = w.owner
	}
	k := &telegram.Keyboard{}
	var deleteButtons []telegram.Button
	choiceCount := 0
	if (c.action == "model" || c.action == "args") && len(c.uiPages) > 0 {
		page := c.page
		if c.action == "args" {
			page = c.argsPage
		}
		choiceCount = c.uiPages[page].end - c.uiPages[page].start
	}
	for i, label := range options {
		button := telegram.Button{Text: label, CallbackData: fmt.Sprintf("%s:%d", token, i)}
		if c.action == "binding_delete" || c.action == "session_delete" {
			if i == 0 || c.action == "binding_delete" && i == 1 {
				button.Style = "danger"
			}
			deleteButtons = append(deleteButtons, button)
		} else if i < choiceCount {
			appendSelectionButton(k, i, button)
		} else {
			k.InlineKeyboard = append(k.InlineKeyboard, []telegram.Button{button})
		}
	}
	if len(deleteButtons) != 0 {
		k.InlineKeyboard = append(k.InlineKeyboard, deleteButtons)
	}
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	w.touchActivity()
	defer cancel()
	if c.action == "binding_delete" && len(parts) > 1 {
		for _, part := range parts[:len(parts)-1] {
			if _, err := w.b.tg.Send(ctx, w.key.chat, w.key.thread, part, telegram.SendOptions{}); err != nil {
				w.say(w.tr(i18n.Msg.FailedSendConfirmationOperationCanceled))
				return
			}
		}
	}
	message, e := w.b.tg.Send(ctx, w.key.chat, w.key.thread, title, telegram.SendOptions{Keyboard: k})
	if e != nil {
		w.cancelUI(c)
		w.say(w.tr(i18n.Msg.FailedSendConfirmationOperationCanceled))
		return
	}
	c.messageID = message.MessageID
	w.confirms[token] = c
	if c.action != "new" && c.action != "autoresearch_clear" && !w.consumeFinalAction() {
		return
	}
	w.holdFinalAction()
}
func (w *worker) queueCallback(ctx context.Context, q *telegram.CallbackQuery, token, action string, c confirmation) callbackResult {
	if (!c.expires.IsZero() && time.Now().After(c.expires)) || c.generation != w.conversationGeneration() || q.Message == nil || q.Message.MessageID != c.messageID {
		delete(w.confirms, token)
		if q.Message != nil && q.Message.MessageID == c.messageID {
			w.clearKeyboard(c.messageID)
		}
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	switch {
	case action == "close":
		if err := w.b.tg.ClearKeyboard(ctx, w.key.chat, c.messageID); err != nil {
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.CouldNotCloseQueueMenuTapCloseAgain))
			return callbackDone
		}
		delete(w.confirms, token)
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.Closed))
	case action == "previous":
		delete(w.confirms, token)
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.Received))
		w.showQueuePage(c, c.page-1, c.messageID)
	case action == "next":
		delete(w.confirms, token)
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.Received))
		w.showQueuePage(c, c.page+1, c.messageID)
	case strings.HasPrefix(action, "cancel:"):
		id, err := strconv.ParseInt(strings.TrimPrefix(action, "cancel:"), 10, 64)
		if err != nil || id <= 0 {
			delete(w.confirms, token)
			w.clearKeyboard(c.messageID)
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
			return callbackDone
		}
		delete(w.confirms, token)
		if w.cancelQueuedTask(id) {
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.CancelledQueuedTask))
		} else {
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.TaskNoLongerQueued))
		}
		w.showQueuePage(c, c.page, c.messageID)
	default:
		delete(w.confirms, token)
		w.clearKeyboard(c.messageID)
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
	}
	return callbackDone
}

func (w *worker) callback(q *telegram.CallbackQuery) callbackResult {
	defer w.beginConsumerPhase("callback", "callback").end()
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	tanHandled := w.tanCallback(ctx, q)
	if tanHandled {
		return callbackDone
	}
	if w.handleFollowupCancel(ctx, q) {
		return callbackDone
	}
	token, index, ok := strings.Cut(q.Data, ":")
	c, exists := w.confirms[token]
	if exists && c.user == q.From.ID {
		defer w.withFinalAction(c.finalAction)()
	}
	if !ok || !exists {
		if owner, isStop := progressStopTokenOwner(token); isStop {
			var messageID int64
			if owner == q.From.ID && q.Message != nil {
				messageID = q.Message.MessageID
			}
			w.queueStopCallbackReply(q.ID, i18n.Msg.ActionExpired, messageID)
			return callbackDone
		}
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	if c.user != q.From.ID {
		if c.action == "stop" {
			w.queueStopCallbackReply(q.ID, i18n.Msg.ActionExpired, 0)
			return callbackDone
		}
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	if c.action == "ask" {
		return w.askCallback(ctx, q, token, index, c)
	}
	if action := c.finalAction; action != nil && !action.finished {
		if err := w.b.db.CheckFinalActionReservation(ctx, action.inboxID); err != nil {
			action.finished = true
			delete(w.confirms, token)
			w.queueKeyboardCleanup(c.messageID)
			if !errors.Is(err, sql.ErrNoRows) {
				w.b.fail(err)
				w.cancel()
			}
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionUnavailable))
			return callbackDone
		}
	}
	if c.uiSelectMenu && (q.Message == nil || q.Message.MessageID != c.messageID) {
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	if c.action == "ui" && (w.client == nil || c.uiClientID != w.client.ID()) {
		delete(w.confirms, token)
		w.queueKeyboardCleanup(c.messageID)
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	if c.action == "autoresearch_clear" && !researchCallbackMessage(q, c, w.key) {
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	if (c.action == "resume" || c.action == "export" || c.action == "session_delete") && (q.Message == nil || q.Message.MessageID != c.messageID) {
		delete(w.confirms, token)
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	if c.action == "queue" {
		return w.queueCallback(ctx, q, token, index, c)
	}
	if c.action == "bindings" || c.action == "binding_delete" {
		return w.bindingCallback(ctx, q, token, index, c)
	}
	messageID := c.messageID
	if c.action == "stop" && messageID == 0 && q.Message != nil {
		messageID = q.Message.MessageID
	}
	if (!c.expires.IsZero() && time.Now().After(c.expires)) || c.generation != w.binding.Generation {
		delete(w.confirms, token)
		if w.previewStopToken == token {
			w.previewStopToken = ""
		}
		if c.action == "stop" {
			w.queueStopCallbackReply(q.ID, i18n.Msg.ActionExpired, messageID)
		} else {
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
			w.clearKeyboard(messageID)
		}
		if c.generation == w.binding.Generation {
			w.cancelUI(c)
		}
		return callbackDone
	}
	if c.uiSelectMenu && (index == "previous" || index == "next") {
		page := c.page - 1
		if index == "next" {
			page = c.page + 1
		}
		pages := len(c.uiPages)
		if page < 0 || page >= pages {
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
			return callbackDone
		}
		if w.showUISelectPage(c, page, c.messageID) {
			delete(w.confirms, token)
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.Received))
		} else {
			delete(w.confirms, token)
			w.clearKeyboard(c.messageID)
		}
		return callbackDone
	}
	if c.action == "stop" && strings.HasPrefix(index, "p") {
		w.pauseCallback(q, token, index, c)
		return callbackDone
	}
	if w.handleProgressFollowup(ctx, q, token, index, c) {
		return callbackDone
	}
	n, err := strconv.Atoi(index)
	if err != nil || n < 0 || (c.action == "stop" && n != 0) || (c.method != "select" && c.action != "stop" && n > 1) || (c.method == "select" && n > len(c.options)) {
		return callbackDone
	}
	if c.uiSelectMenu && n < len(c.options) {
		page := c.uiPages[c.page]
		if n < page.start || n >= page.end {
			_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
			return callbackDone
		}
	}
	if c.action == "stop" {
		if c.active != w.active || c.turn != w.turn || !w.taskRunning() {
			delete(w.confirms, token)
			if w.previewStopToken == token {
				w.previewStopToken = ""
			}
			w.queueStopCallbackReply(q.ID, i18n.Msg.ActionExpired, messageID)
			return callbackDone
		}
		delete(w.confirms, token)
		if w.previewStopToken == token {
			w.previewStopToken = ""
		}
		w.queueStopCallbackReply(q.ID, i18n.Msg.Stopping, messageID)
		w.stopActiveTask()
		return callbackDone
	}
	_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.Received))
	if c.action == "resume" || c.action == "export" {
		delete(w.confirms, token)
		messageID := c.messageID
		if messageID == 0 && q.Message != nil {
			messageID = q.Message.MessageID
		}
		w.selectSession(c, n, messageID)
		return callbackDone
	}
	delete(w.confirms, token)
	if c.action == "args" {
		w.selectArgsFromMenu(c, n)
		return callbackDone
	}
	if c.action == "model" {
		w.selectModel(c, n)
		return callbackDone
	}
	if c.action == "ui" && w.exportingSession != "" {
		text := w.tr(i18n.Msg.WaitCurrentSessionExportFinish)
		w.finishMenuOrSay(c.messageID, text)
		return callbackDone
	}
	w.finishConfirmation(c, n)
	if c.action == "session_delete" {
		if n == 0 {
			w.beginSessionDelete(c)
		}
		return callbackDone
	}
	if c.action == "autoresearch_clear" {
		if n == 0 {
			w.confirmResearchClear(c)
		}
		return callbackDone
	}
	if c.action == "ui" {
		frame := map[string]any{"type": "extension_ui_response", "id": c.uiID}
		if c.method == "confirm" {
			frame["confirmed"] = n == 0
		} else if n >= 0 && n < len(c.options) {
			frame["value"] = c.options[n]
		} else {
			frame["cancelled"] = true
		}
		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		defer cancel()
		client, connected := w.runtimeClient()
		if !connected || client.Send(ctx, frame) != nil {
			w.clearQueue()
			w.retireTaskRuntime(w.tr(i18n.Msg.ConfirmationCouldNotDeliveredOmpStateUncertainWillNot))
			return callbackUncertain
		}
		p := w.pendingSubmission
		if p != nil && p.q.bridgeReview && c.uiSelectMenu && c.active == p.q.id && c.turn == w.turn {
			// A delivery receipt alone is not proof that the command stopped.
			w.reviewCancelled = n == len(c.options)
		}
		w.touchActivity()
		w.touchBinding()
		return callbackDone
	}
	if c.method == "select" && n == len(c.options) {
		return callbackDone
	}
	if c.action == "thinking" {
		w.selectThinking(c, n)
		return callbackDone
	}
	if n != 0 {
		return callbackDone
	}
	switch c.action {
	case "new":
		if !filepath.IsAbs(c.workspace) {
			w.say(w.tr(i18n.Msg.InvalidWorkingDirectoryExistingInstanceStillRunning))
			return callbackDone
		}
		if err := os.MkdirAll(c.workspace, 0700); err != nil {
			w.say(w.tr(i18n.Msg.CannotCreateWorkingDirectoryExistingInstanceStillRunning))
			return callbackDone
		}
		w.start(false, c.workspace, "", true)
	}
	return callbackDone
}

// Menu completion records the user's choice, not the operation's success.
func (w *worker) finishConfirmation(c confirmation, index int) {
	if c.uiSelectMenu {
		w.finishNativeSelection(c, index)
		return
	}
	cancelled := index != 0
	if c.method == "select" {
		cancelled = index == len(c.options)
	}
	text := w.tr(i18n.Msg.Cancel)
	if cancelled {
		if c.uiTitle != "" {
			text += "\n" + c.uiTitle
		}
	} else {
		if c.method == "select" {
			text = w.tr(i18n.Msg.Selected, c.options[index])
			if c.action == "model" || c.action == "thinking" {
				text += w.tr(i18n.Msg.Applying)
			}
		} else {
			text = w.tr(i18n.Msg.Confirmed)
			if c.uiTitle != "" {
				text += "\n" + c.uiTitle
			}
		}
	}
	text = truncateUTF8(text, 3700)
	w.finishMenu(c.messageID, text)
}

func (w *worker) nativeSelectionText(c confirmation, footer string, completed bool) string {
	if !completed {
		return w.selectionPageText(c.uiQuestion, c.uiPages[c.page], c.page, len(c.uiPages), c.uiHistory, footer)
	}
	history := ""
	if c.uiHistory != "" {
		history = strings.TrimPrefix(askLiteral(c.uiHistory, 600), "\n") + "\n"
	}
	return history + w.askQuestionTextBudget(c.uiQuestion, 0, len(c.options), footer, 3700-len(history), true)
}

func (w *worker) finishNativeSelection(c confirmation, index int) {
	cancelled := index == len(c.options)
	footer := askLiteral(w.tr(i18n.Msg.Cancel), 1500)
	if !cancelled {
		footer = "**" + w.tr(i18n.Msg.AskChoice) + "**" + askLine(askLiteral(askOptionLabel(index, c.uiQuestion.Options[index].Label), 1400))
	}
	finished := w.finishMenu(c.messageID, w.nativeSelectionText(c, footer, true))
	if !finished || cancelled || c.active == 0 || c.turn == 0 || c.active != w.active || c.turn != w.turn {
		return
	}
	for _, pending := range w.confirms {
		if pending.action == "ui" {
			return
		}
	}
	summary := truncateUTF8(menuText(c.uiQuestion.Question, 100)+": "+askOptionLabel(index, menuText(c.uiQuestion.Options[index].Label, 180)), 600)
	if c.uiHistory != "" {
		summary += "\n\n" + truncateUTF8(c.uiHistory, max(0, 1200-len(summary)-2))
	}
	w.uiSelection = nativeSelectionReceipt{
		messageID: c.messageID, text: summary, clientID: c.uiClientID,
		generation: c.generation, active: c.active, turn: c.turn,
	}
}

func (w *worker) finishMenu(messageID int64, text string) bool {
	return w.editFinishedMenu(messageID, truncateUTF8(text, 3700))
}

func (w *worker) editFinishedMenu(messageID int64, text string) bool {
	defer w.beginConsumerPhase("telegram", "finish_menu").end()
	if messageID == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	keyboard := &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{}}
	err := w.b.tg.Edit(ctx, w.key.chat, messageID, text, keyboard)
	if err != nil {
		w.queueKeyboardCleanup(messageID)
		return false
	}
	return true
}

func (w *worker) finishMenuOrSay(messageID int64, text string) {
	finished := w.finishMenu(messageID, text)
	if !finished {
		w.say(text)
	}
}

type stopCallbackReply struct {
	id   string
	text string
}

func (w *worker) queueStopCallbackReply(id string, message i18n.Message, messageID int64) {
	w.queueKeyboardCleanup(messageID)
	if w.ctx.Err() != nil {
		return
	}
	if w.stopCallbackReplies == nil {
		replies := make(chan stopCallbackReply, 32)
		w.stopCallbackReplies = replies
		parent, tg := w.ctx, w.b.tg
		w.background.Add(1)
		go func() {
			defer w.background.Done()
			for {
				select {
				case <-parent.Done():
					return
				case reply := <-replies:
					ctx, cancel := context.WithTimeout(parent, 5*time.Second)
					_ = tg.AnswerCallback(ctx, reply.id, reply.text)
					cancel()
				}
			}
		}()
	}
	// Stop tokens are already checked; UI receipts are expendable under backpressure.
	select {
	case w.stopCallbackReplies <- stopCallbackReply{id: id, text: w.tr(message)}:
	default:
	}
}

func (w *worker) clearKeyboard(messageID int64) {
	defer w.beginConsumerPhase("telegram", "clear_keyboard").end()
	w.clearKeyboardRequest(messageID)
}

// clearKeyboardRequest also runs in background cleanup; it must not touch actor diagnostics.
func (w *worker) clearKeyboardRequest(messageID int64) {
	if messageID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	_ = w.b.tg.ClearKeyboard(ctx, w.key.chat, messageID)
}

// Inline ForceReply has no selective targeting; use it only in the owner's private chat.
func (w *worker) inlineForceReplyUser(user int64) bool {
	return user > 0 && w.key.chat == user
}

// Clearing this message's inline keyboard cannot dismiss a newer input message.
func (w *worker) queueInlineInputReceipt(messageID int64, text string) {
	if messageID == 0 {
		return
	}
	tg, logger, key := w.b.tg, w.b.telegramLog, w.key
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		if text == "" {
			err = tg.ClearKeyboard(ctx, key.chat, messageID)
		} else {
			err = tg.Edit(ctx, key.chat, messageID, text, &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{}})
		}
		if err != nil {
			logTelegramFailure(logger, slog.LevelWarn, "force_reply_cleanup_failed", "Inline input completion failed", err,
				slog.Int64("chat_id", key.chat), slog.Int64("thread_id", key.thread), slog.Int64("message_id", messageID))
		}
	}()
}

// Reserve ordering before launching prompt/receipt delivery.
func (w *worker) orderForceReply() (<-chan struct{}, chan struct{}) {
	w.forceReplyMu.Lock()
	defer w.forceReplyMu.Unlock()
	previous := w.forceReplyTail
	next := make(chan struct{})
	w.forceReplyTail = next
	return previous, next
}

// Only ordered delivery jobs access forceReplyPrompts.
func (w *worker) sendForceReply(ctx context.Context, text string, options telegram.SendOptions, user int64) (telegram.Message, error) {
	message, err := w.b.tg.Send(ctx, w.key.chat, w.key.thread, text, options)
	if message.MessageID != 0 {
		if w.forceReplyPrompts == nil {
			w.forceReplyPrompts = make(map[int64]int64)
		}
		w.forceReplyPrompts[user] = message.MessageID
	}
	return message, err
}

// A user reply consumes ForceReply without sending another Telegram message.
func (w *worker) forgetForceReply(messageID, user int64) {
	if messageID == 0 {
		return
	}
	previous, next := w.orderForceReply()
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer close(next)
		if previous != nil {
			<-previous
		}
		if w.forceReplyPrompts[user] == messageID {
			w.forceReplyPrompts[user] = 0
		}
	}()
}

func (w *worker) queueForceReplyCleanup(messageID, user int64) {
	w.queueForceReplyReceipt(messageID, user, w.tr(i18n.Msg.TextInputClosed), false)
}

func (w *worker) queueForceReplyReceipt(messageID, user int64, text string, always bool) {
	if messageID == 0 {
		return
	}
	previous, next := w.orderForceReply()
	tg, logger, key := w.b.tg, w.b.telegramLog, w.key
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer close(next)
		if previous != nil {
			<-previous
		}
		current, known := w.forceReplyPrompts[user]
		if known && current != messageID && !always {
			return
		}
		options := telegram.SendOptions{ReplyToMessageID: messageID}
		if !known || current == messageID {
			options.RemoveKeyboard = &telegram.ReplyKeyboardRemove{RemoveKeyboard: true, Selective: true}
		}
		// The explicit mention preserves selective targeting after reply fallback.
		text = "[" + text + "](tg://user?id=" + strconv.FormatInt(user, 10) + ")"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := tg.Send(ctx, key.chat, key.thread, text, options)
		if err != nil {
			logTelegramFailure(logger, slog.LevelWarn, "force_reply_cleanup_failed", "ForceReply completion receipt failed", err,
				slog.Int64("chat_id", key.chat), slog.Int64("thread_id", key.thread), slog.Int64("message_id", messageID))
		} else if options.RemoveKeyboard != nil {
			if w.forceReplyPrompts == nil {
				w.forceReplyPrompts = make(map[int64]int64)
			}
			w.forceReplyPrompts[user] = 0
		}
	}()
}

func (w *worker) drainForceReplyResults() {
	for {
		select {
		case result := <-w.operations:
			switch result.kind {
			case "ask_display":
				result := result.meta.(askDisplay)
				w.closeAskInput(result.request, result.inputID, result.inlineInput || result.inputInline)
			case "followup_prompt":
				result := result.meta.(followupPromptResult)
				w.finishFollowupPrompt(result.messageID, result.user, result.token, result.inline, "")
			}
		default:
			return
		}
	}
}

func (w *worker) queueKeyboardCleanup(messageID int64) {
	if messageID == 0 || w.ctx.Err() != nil {
		return
	}
	if w.keyboardCleanup == nil {
		w.keyboardCleanup = make(chan int64, 32)
		w.background.Add(1)
		go func() {
			defer w.background.Done()
			for {
				select {
				case <-w.ctx.Done():
					return
				case id := <-w.keyboardCleanup:
					w.clearKeyboardRequest(id)
				}
			}
		}()
	}
	// Tokens are already invalidated; UI cleanup is expendable under backpressure.
	select {
	case w.keyboardCleanup <- messageID:
	default:
	}
}

func (w *worker) expireStartIntent(now time.Time) {
	defer w.beginConsumerPhase("store", "expire_start_intent").end()
	if w.startIntent == nil || w.b.cfg.DatabaseRetentionDays == 0 || w.client != nil || w.runtime != runtimeReleased || w.restoring || now.Sub(w.lastIntentRetentionCheck) < databaseJanitorInterval {
		return
	}
	w.lastIntentRetentionCheck = now
	cutoff := now.AddDate(0, 0, -w.b.cfg.DatabaseRetentionDays).Unix()
	expired, err := w.b.db.ExpireStart(w.ctx, *w.startIntent, cutoff)
	if err != nil {
		if w.ctx.Err() == nil {
			w.b.storeLog.Error("startup intent cleanup failed", "event", "cleanup_failed", "error_kind", "persistence")
			w.b.fail(err)
		}
		return
	}
	if expired {
		w.startIntent = nil
		w.b.bindingsEpoch.Add(1)
		w.log.Info("expired startup intent removed", "event", "cleanup_completed")
	}
}

func (w *worker) cancelStart() bool {
	if w.startIntent == nil {
		return true
	}
	if err := w.b.db.CancelStart(*w.startIntent); err != nil {
		w.b.fail(err)
		return false
	}
	w.startIntent = nil
	return true
}

const uiSelectPageSize = 10

func (w *worker) showUISelectPage(c confirmation, page int, messageID int64) bool {
	defer w.beginConsumerPhase("telegram", "show_ui_select_page").end()
	pages := len(c.uiPages)
	if page < 0 || page >= pages {
		return false
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		w.cancelUI(c)
		w.say(w.tr(i18n.Msg.CannotCreateNativeSelectionMenuDialogCanceled))
		return false
	}
	token := hex.EncodeToString(random[:])
	c.page = page
	text := w.nativeSelectionText(c, "", false)
	keyboard := &telegram.Keyboard{}
	current := c.uiPages[page]
	for i := current.start; i < current.end; i++ {
		appendSelectionButton(keyboard, i-current.start, telegram.Button{Text: strconv.Itoa(i + 1), CallbackData: fmt.Sprintf("%s:%d", token, i)})
	}
	var navigation []telegram.Button
	if page > 0 {
		navigation = append(navigation, telegram.Button{Text: w.tr(i18n.Msg.Previous), CallbackData: token + ":previous"})
	}
	if page+1 < pages {
		navigation = append(navigation, telegram.Button{Text: w.tr(i18n.Msg.Next), CallbackData: token + ":next"})
	}
	navigation = append(navigation, telegram.Button{Text: w.tr(i18n.Msg.Cancel), CallbackData: fmt.Sprintf("%s:%d", token, len(c.options))})
	keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, navigation)
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	var err error
	if messageID != 0 {
		err = w.b.tg.Edit(ctx, w.key.chat, messageID, text, keyboard)
		var apiErr *telegram.APIError
		// Only a missing receipt from a completed menu can fall back to a new message.
		if c.messageID == 0 && !telegram.DeliveryUncertain(err) && errors.As(err, &apiErr) && apiErr != nil &&
			apiErr.Code == http.StatusBadRequest && strings.Contains(strings.ToLower(apiErr.Description), "message to edit not found") {
			messageID = 0
		}
	}
	if messageID == 0 {
		var message telegram.Message
		message, err = w.b.tg.Send(ctx, w.key.chat, w.key.thread, text, telegram.SendOptions{Keyboard: keyboard})
		messageID = message.MessageID
	}
	if err != nil {
		w.cancelUI(c)
		w.say(w.tr(i18n.Msg.FailedDisplayNativeSelectionMenuDialogCanceled))
		return false
	}
	c.page, c.messageID = page, messageID
	w.confirms[token] = c
	w.touchActivity()
	return true
}

// OMP numbers some native menu labels before Bridge assigns button numbers.
func nativeSelectionLabel(title, option string, index int) string {
	if title == "Review Mode" {
		switch option {
		case "1. Review against a base branch (PR Style)", "2. Review uncommitted changes", "3. Review a specific commit", "4. Review a specific PR/MR", "5. Custom review instructions":
			return option[3:]
		}
	}
	if strings.HasPrefix(title, "Select repository in ") || title == "Resume an annotation draft" {
		return strings.TrimPrefix(option, strconv.Itoa(index+1)+". ")
	}
	return option
}

func (w *worker) ui(e rpcEvent) {
	client, connected := w.runtimeClient()
	if !connected {
		return
	}
	switch e.Method {
	case "ask", "form", "editor", "input", "confirm", "select":
		admitted := w.admitUI(e, client)
		if !admitted {
			return
		}
	}
	w.applyUI(e, client)
}

// applyUI handles admitted requests and native cancellation without readmission.
func (w *worker) applyUI(e rpcEvent, client *omp.Client) {
	switch e.Method {
	case "ask", "form", "editor", "input":
		w.beginAsk(e)
	case "confirm", "select":
		var msg string
		_ = json.Unmarshal(e.Message, &msg)
		c := confirmation{action: "ui", uiID: e.ID, uiClientID: client.ID(), method: e.Method, options: e.Options}
		previous := w.uiSelection
		w.uiSelection = nativeSelectionReceipt{}
		planHandled := w.beginPlanApproval(e)
		if planHandled {
			return
		}
		if e.Method == "confirm" {
			w.confirm(c, e.Title+"\n"+msg, []string{w.tr(i18n.Msg.Confirm), w.tr(i18n.Msg.Cancel)})
			return
		}
		if len(e.Options) == 0 {
			w.cancelUI(c)
			w.say(w.tr(i18n.Msg.NumberOptionsUnsupportedDialogCanceled))
			return
		}
		c.user, c.generation, c.uiSelectMenu = w.owner, w.binding.Generation, true
		c.active, c.turn = w.active, w.turn
		c.uiQuestion.Question = strings.TrimSpace(e.Title + "\n" + msg)
		if c.uiQuestion.Question == "" {
			c.uiQuestion.Question = w.tr(i18n.Msg.ChooseOption)
		}
		c.uiQuestion.Options = make([]askOption, len(e.Options))
		for i, option := range e.Options {
			c.uiQuestion.Options[i].Label = nativeSelectionLabel(e.Title, option, i)
			if i < len(e.OptionDetails) {
				c.uiQuestion.Options[i].Description = e.OptionDetails[i].Description
				c.uiQuestion.Options[i].Preview = e.OptionDetails[i].Preview
			}
		}
		c.uiPages = selectionPages(c.uiQuestion.Options)
		messageID := int64(0)
		if w.taskActive() && previous.messageID != 0 && previous.clientID == client.ID() &&
			previous.generation == w.binding.Generation && previous.active == w.active && previous.turn == w.turn {
			messageID = previous.messageID
			c.uiHistory = previous.text
		}
		w.showUISelectPage(c, 0, messageID)
	case "cancel":
		if w.ask != nil && w.ask.id == e.TargetID {
			w.endAsk(false)
		}
		w.uiSelection = nativeSelectionReceipt{}
		for token, c := range w.confirms {
			if c.action == "ui" && c.uiID != "" && c.uiID == e.TargetID {
				w.dropConfirmation(token, c)
			}
		}
	}
}
func (w *worker) cancelUI(c confirmation) {
	if client, connected := w.runtimeClient(); c.uiID != "" && connected && c.uiClientID == client.ID() {
		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		defer cancel()
		_ = client.Send(ctx, map[string]any{"type": "extension_ui_response", "id": c.uiID, "cancelled": true})
	}
}

// Programmatic invalidation removes the Telegram token first. Explicit runtime
// teardown may then cancel a current-generation native UI.
func (w *worker) dropConfirmation(token string, c confirmation) {
	delete(w.confirms, token)
	w.releaseFinalAction(c.finalAction)
	if w.previewStopToken == token {
		w.previewStopToken = ""
	}
	w.queueKeyboardCleanup(c.messageID)
}

func (w *worker) clearConfirmations() {
	w.endAsk(true)
	if len(w.followupInputs) != 0 {
		w.cancelFollowupInputs()
	}
	w.uiSelection = nativeSelectionReceipt{}
	for token, c := range w.confirms {
		w.dropConfirmation(token, c)
	}
}

func (w *worker) clearTaskConfirmations() {
	w.endAsk(true)
	w.uiSelection = nativeSelectionReceipt{}
	for token, c := range w.confirms {
		if c.action == "queue" || c.action == "resume" || c.action == "export" || c.action == "session_delete" {
			continue
		}
		w.dropConfirmation(token, c)
	}
}

func (w *worker) clearRuntimeConfirmations() {
	w.endAsk(true)
	for token, c := range w.confirms {
		if c.action == "resume" {
			continue
		}
		w.dropConfirmation(token, c)
		if c.action == "ui" && c.generation == w.binding.Generation {
			w.cancelUI(c)
		}
	}
}

func (w *worker) expire(now time.Time) {
	for token, c := range w.confirms {
		if !c.expires.IsZero() && now.After(c.expires) {
			w.dropConfirmation(token, c)
			if c.generation == w.binding.Generation {
				w.cancelUI(c)
			}
		}
	}
	w.expireFollowupInputs(now)
	w.expireAlbums(now)
}
func split(s string, limit int) []string {
	var out []string
	start, n := 0, 0
	for i, r := range s {
		size := utf16.RuneLen(r)
		if size < 0 {
			size = 1
		}
		if n+size > limit {
			out = append(out, s[start:i])
			start = i
			n = 0
		}
		n += size
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
