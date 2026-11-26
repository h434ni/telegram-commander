package bot

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"golang.org/x/net/proxy"

	"github.com/azolfagharj/telegram-commander/internal/config"
	"github.com/azolfagharj/telegram-commander/internal/executor"
	"github.com/azolfagharj/telegram-commander/internal/function"
)

// App wires config, functions, executor and Telegram handlers.
type App struct {
	Cfg        *config.Config
	Registry   *function.Registry
	Exec       executor.Executor
	Index      *Index
	Log        *slog.Logger
	TreeState  *TreeStateManager
	runs       *runGuard
	httpClient *http.Client

	navMu     sync.Mutex
	nav       map[int64]userMenu
	confirmMu sync.Mutex
	confirms  map[int64]confirmWait

	// Per-chat locks keep outbound sends ordered during retries.
	sendMu    sync.Mutex
	sendLocks map[int64]*sync.Mutex
}

type userMenu struct {
	nodeID string
	page   int
	// messageID is the last navigation screen (menu, confirm, or run prompt).
	// Running and command results are not stored here, so they stay in the chat.
	messageID        int
	chatID           int64
	awaiting         bool
	awaitingButtonID string
}

type confirmWait struct {
	buttonID string
	input    string
	expires  time.Time
}

// NewApp builds an App from loaded pieces.
func NewApp(cfg *config.Config, reg *function.Registry, exec executor.Executor, log *slog.Logger) *App {
	if log == nil {
		log = slog.Default()
	}
	idx := BuildIndex(cfg.Menu, cfg.MenuColumns, cfg.PageSize)
	idx.EnableRunCommand = cfg.EnableRunCommand
	home := ""
	if cfg != nil && cfg.WorkDir != "" {
		home = cfg.WorkDir
	}
	var client *http.Client
	if cfg != nil {
		client, _ = HTTPClient(cfg.Telegram)
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &App{
		Cfg:        cfg,
		Registry:   reg,
		Exec:       exec,
		Index:      idx,
		Log:        log,
		TreeState:  NewTreeStateManager(home),
		runs:       newRunGuard(),
		httpClient: client,
		nav:        make(map[int64]userMenu),
		confirms:   make(map[int64]confirmWait),
		sendLocks:  make(map[int64]*sync.Mutex),
	}
}

// chatSendLock returns the mutex for chatID, creating it if needed.
// chatID 0 means "no chat" (e.g. some callback answers); callers skip locking.
func (a *App) chatSendLock(chatID int64) *sync.Mutex {
	if chatID == 0 {
		return nil
	}
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	m, ok := a.sendLocks[chatID]
	if !ok {
		m = &sync.Mutex{}
		a.sendLocks[chatID] = m
	}
	return m
}

// telegramCall runs one outbound Telegram API call with per-chat locking and
// delivery retries from config.
func (a *App) telegramCall(ctx context.Context, chatID int64, op func() error) error {
	if mu := a.chatSendLock(chatID); mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	return sendWithRetry(
		ctx,
		op,
		a.Cfg.DeliveryRetryBackoff.Duration,
		a.Cfg.DeliveryRetryBackoffMax.Duration,
		a.Cfg.DeliveryRetryTTL.Duration,
		defaultRetryClock,
	)
}

// HTTPClient builds an HTTP client with optional proxy and TLS skip-verify.
func HTTPClient(cfg config.TelegramConfig) (*http.Client, error) {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.Insecure}, //nolint:gosec // configurable by admin
	}
	if cfg.Proxy.Enabled {
		u, err := url.Parse(cfg.Proxy.URL)
		if err != nil {
			return nil, fmt.Errorf("parse proxy url: %w", err)
		}
		switch u.Scheme {
		case "socks5", "socks5h":
			var auth *proxy.Auth
			if u.User != nil {
				pass, _ := u.User.Password()
				auth = &proxy.Auth{User: u.User.Username(), Password: pass}
			}
			dialer, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
			if err != nil {
				return nil, fmt.Errorf("socks5 dialer: %w", err)
			}
			cd, ok := dialer.(proxy.ContextDialer)
			if !ok {
				return nil, fmt.Errorf("socks5 dialer does not support DialContext")
			}
			transport.DialContext = cd.DialContext
		case "http", "https":
			transport.Proxy = http.ProxyURL(u)
		default:
			return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
		}
	}
	return &http.Client{Transport: transport, Timeout: 0}, nil
}

// NewBot creates a go-telegram/bot instance configured for this app.
func (a *App) NewBot() (*bot.Bot, error) {
	client, err := HTTPClient(a.Cfg.Telegram)
	if err != nil {
		return nil, err
	}
	a.httpClient = client
	opts := []bot.Option{
		bot.WithHTTPClient(60*time.Second, client),
		bot.WithServerURL(strings.TrimRight(a.Cfg.Telegram.API, "/")),
		bot.WithErrorsHandler(func(err error) {
			a.Log.Warn("telegram client error", "err", err)
		}),
		bot.WithDefaultHandler(a.defaultHandler),
		bot.WithCallbackQueryDataHandler("", bot.MatchTypePrefix, a.handleCallback),
		bot.WithMessageTextHandler("start", bot.MatchTypeCommandStartOnly, a.handleStart),
		bot.WithMessageTextHandler("help", bot.MatchTypeCommandStartOnly, a.handleHelp),
	}
	return bot.New(a.Cfg.Telegram.BotToken, opts...)
}

// Start runs long polling until ctx is cancelled.
func (a *App) Start(ctx context.Context) error {
	b, err := a.NewBot()
	if err != nil {
		return err
	}
	a.Log.Info("bot starting")
	b.Start(ctx)
	return nil
}

func (a *App) isAllowed(user *models.User) bool {
	if user == nil {
		return false
	}
	uid := strconv.FormatInt(user.ID, 10)
	uname := strings.ToLower(user.Username)
	for _, entry := range a.Cfg.Telegram.AllowedUsers {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if e == uid {
			return true
		}
		if strings.EqualFold(strings.TrimPrefix(e, "@"), uname) && uname != "" {
			return true
		}
	}
	return false
}

func (a *App) denyMessage(user *models.User) string {
	uname := user.Username
	if uname == "" {
		uname = "(none)"
	}
	return fmt.Sprintf(
		"You are not allowed to use this bot.\nYour user_id: %d\nYour username: %s\nContact the admin to get access.",
		user.ID, uname,
	)
}

func (a *App) defaultHandler(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.CallbackQuery != nil {
		return
	}
	if update.Message == nil || update.Message.From == nil {
		return
	}
	if !a.isAllowed(update.Message.From) {
		chatID := update.Message.Chat.ID
		_ = a.telegramCall(ctx, chatID, func() error {
			_, err := b.SendMessage(ctx, &bot.SendMessageParams{
				ChatID: chatID,
				Text:   a.denyMessage(update.Message.From),
			})
			return err
		})
		return
	}
	if a.handleTreeMessage(ctx, b, update.Message) {
		return
	}
	a.handleMenuText(ctx, b, update.Message)
}

func (a *App) handleStart(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.Message == nil || update.Message.From == nil {
		return
	}
	if !a.isAllowed(update.Message.From) {
		chatID := update.Message.Chat.ID
		_ = a.telegramCall(ctx, chatID, func() error {
			_, err := b.SendMessage(ctx, &bot.SendMessageParams{
				ChatID: chatID,
				Text:   a.denyMessage(update.Message.From),
			})
			return err
		})
		return
	}
	chatID := update.Message.Chat.ID
	userID := update.Message.From.ID
	a.sendMenu(ctx, b, chatID, userID, "", 0)
}

func (a *App) handleHelp(ctx context.Context, b *bot.Bot, update *models.Update) {
	if update.Message == nil || update.Message.From == nil {
		return
	}
	if !a.isAllowed(update.Message.From) {
		chatID := update.Message.Chat.ID
		_ = a.telegramCall(ctx, chatID, func() error {
			_, err := b.SendMessage(ctx, &bot.SendMessageParams{
				ChatID: chatID,
				Text:   a.denyMessage(update.Message.From),
			})
			return err
		})
		return
	}
	text := "telegram-commander\n\n/start - open menu\n/help - show this help"
	if a.Cfg.EnableRunCommand {
		text += "\nTap Run Command to type a shell command."
	}
	chatID := update.Message.Chat.ID
	_ = a.telegramCall(ctx, chatID, func() error {
		_, err := b.SendMessage(ctx, &bot.SendMessageParams{
			ChatID: chatID,
			Text:   text,
		})
		return err
	})
}

func (a *App) handleCallback(ctx context.Context, b *bot.Bot, update *models.Update) {
	cq := update.CallbackQuery
	if cq == nil {
		return
	}
	a.Log.Info("handleCallback received", "data", cq.Data, "id", cq.ID)
	chatID := int64(0)
	if cq.Message.Message != nil {
		chatID = cq.Message.Message.Chat.ID
	}
	user := cq.From
	if !a.isAllowed(&user) {
		_ = a.telegramCall(ctx, chatID, func() error {
			_, err := b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
				CallbackQueryID: cq.ID,
				Text:            a.denyMessage(&user),
				ShowAlert:       true,
			})
			return err
		})
		return
	}
	if chatID == 0 {
		return
	}

	if strings.HasPrefix(cq.Data, cbTreePrefix) {
		a.handleTreeCallback(ctx, b, cq)
		return
	}

	_ = a.telegramCall(ctx, chatID, func() error {
		_, err := b.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
			CallbackQueryID: cq.ID,
			ShowAlert:       false,
		})
		return err
	})
	a.applyAction(ctx, b, chatID, &user, cq.Data)
}

func (a *App) handleMenuText(ctx context.Context, b *bot.Bot, msg *models.Message) {
	text := strings.TrimSpace(msg.Text)
	chatID := msg.Chat.ID
	userID := msg.From.ID
	if text == "" {
		a.showStatus(ctx, b, chatID, userID, "Use /start to open the menu.")
		return
	}

	if text == "/cancel" {
		a.setAwaiting(userID, false)
		a.clearConfirm(userID)
		st := a.getNav(userID)
		a.sendMenu(ctx, b, chatID, userID, st.nodeID, st.page)
		return
	}

	switch text {
	case btnHome:
		a.setAwaiting(userID, false)
		a.applyAction(ctx, b, chatID, msg.From, cbHome)
		return
	case btnBack:
		a.setAwaiting(userID, false)
		a.applyAction(ctx, b, chatID, msg.From, cbBack)
		return
	case btnCancel:
		a.setAwaiting(userID, false)
		a.clearConfirm(userID)
		st := a.getNav(userID)
		a.sendMenu(ctx, b, chatID, userID, st.nodeID, st.page)
		return
	case btnRunCommand:
		if a.Cfg.EnableRunCommand {
			a.promptRunCommand(ctx, b, chatID, userID)
			return
		}
	}

	if a.isAwaiting(userID) {
		buttonID := a.getAwaitingButtonID(userID)
		a.setAwaiting(userID, false)
		if buttonID != "" {
			node := a.Index.ByID[buttonID]
			if node != nil {
				if node.Confirm {
					a.showConfirm(ctx, b, chatID, userID, node, text)
					return
				}
				a.executeButton(ctx, b, chatID, msg.From, node, text)
				return
			}
		}
		a.executeRawCommand(ctx, b, chatID, msg.From, text)
		return
	}

	switch text {
	case btnPrev:
		a.applyAction(ctx, b, chatID, msg.From, cbPrev)
		return
	case btnNext:
		a.applyAction(ctx, b, chatID, msg.From, cbNext)
		return
	case btnYes:
		a.applyAction(ctx, b, chatID, msg.From, cbYes)
		return
	case btnCancel:
		a.applyAction(ctx, b, chatID, msg.From, cbCancel)
		return
	}

	st := a.getNav(userID)
	node := a.Index.ChildByLabel(st.nodeID, text)
	if node == nil {
		if a.tryOpenTreePath(ctx, b, chatID, msg.From, text) {
			return
		}
		if strings.HasPrefix(text, "/") {
			a.showStatus(ctx, b, chatID, userID, "Use /start to open the menu.")
			return
		}
		a.showStatus(ctx, b, chatID, userID, "Unknown option. Use /start to open the menu.")
		return
	}
	if node.Type == "category" {
		a.applyAction(ctx, b, chatID, msg.From, cbOpen+node.ID)
		return
	}
	a.applyAction(ctx, b, chatID, msg.From, cbRun+node.ID)
}

func (a *App) applyAction(ctx context.Context, b *bot.Bot, chatID int64, user *models.User, data string) {
	userID := user.ID
	st := a.getNav(userID)

	switch {
	case data == cbHome:
		a.clearConfirm(userID)
		a.sendMenu(ctx, b, chatID, userID, "", 0)
	case data == cbBack:
		a.clearConfirm(userID)
		parent := ""
		if st.nodeID != "" {
			if n := a.Index.ByID[st.nodeID]; n != nil {
				parent = n.ParentID
			}
		}
		a.sendMenu(ctx, b, chatID, userID, parent, 0)
	case data == cbPrev:
		page := st.page - 1
		if page < 0 {
			return
		}
		a.sendMenu(ctx, b, chatID, userID, st.nodeID, page)
	case data == cbNext:
		view, err := a.Index.BuildMenu(st.nodeID, st.page)
		if err != nil || !view.HasNext {
			return
		}
		a.sendMenu(ctx, b, chatID, userID, st.nodeID, st.page+1)
	case data == cbYes:
		buttonID, input, ok := a.consumeConfirm(userID)
		if !ok {
			a.showStatus(ctx, b, chatID, userID, "Confirmation expired. Please try again.")
			return
		}
		node := a.Index.ByID[buttonID]
		if node == nil {
			return
		}
		a.executeButton(ctx, b, chatID, user, node, input)
	case data == cbCancel:
		a.clearConfirm(userID)
		a.sendMenu(ctx, b, chatID, userID, st.nodeID, st.page)
	case strings.HasPrefix(data, cbOpen):
		id := strings.TrimPrefix(data, cbOpen)
		node := a.Index.ByID[id]
		if node == nil || node.Type != "category" {
			return
		}
		a.clearConfirm(userID)
		a.sendMenu(ctx, b, chatID, userID, node.ID, 0)
	case strings.HasPrefix(data, cbRun):
		id := strings.TrimPrefix(data, cbRun)
		node := a.Index.ByID[id]
		if node == nil || node.Type != "button" {
			return
		}
		if node.Prompt != "" {
			a.promptButtonInput(ctx, b, chatID, userID, node)
			return
		}
		if node.Confirm {
			a.showConfirm(ctx, b, chatID, userID, node, "")
			return
		}
		a.executeButton(ctx, b, chatID, user, node, "")
	}
}

func (a *App) sendMenu(ctx context.Context, b *bot.Bot, chatID, userID int64, nodeID string, page int) {
	view, err := a.Index.BuildMenu(nodeID, page)
	if err != nil {
		a.Log.Error("keyboard", "err", err)
		nodeID = ""
		page = 0
		view, err = a.Index.BuildMenu("", 0)
		if err != nil {
			return
		}
	}
	page = view.Page
	a.setAwaiting(userID, false)
	a.setLocation(userID, nodeID, page)
	a.sendNav(ctx, b, chatID, userID, view.Title, view.Reply, "")
}

func (a *App) currentReplyMarkup(userID int64) models.ReplyMarkup {
	st := a.getNav(userID)
	view, err := a.Index.BuildMenu(st.nodeID, st.page)
	if err != nil {
		view, err = a.Index.BuildMenu("", 0)
		if err != nil {
			return nil
		}
	}
	return view.Reply
}

func (a *App) showStatus(ctx context.Context, b *bot.Bot, chatID, userID int64, text string) {
	a.sendKeep(ctx, b, chatID, text, a.currentReplyMarkup(userID), "")
}

// sendNav shows a navigation screen (menu, confirm, or run prompt) and
// deletes the previous navigation screen so those titles do not pile up.
func (a *App) sendNav(ctx context.Context, b *bot.Bot, chatID, userID int64, text string, reply models.ReplyMarkup, parseMode models.ParseMode) {
	msg := a.sendKeep(ctx, b, chatID, text, reply, parseMode)
	if msg == nil {
		return
	}
	old := a.getNav(userID)
	a.setMessageID(userID, chatID, msg.ID)
	if old.messageID != 0 && old.chatID == chatID {
		a.deleteMessage(ctx, b, old.chatID, old.messageID)
	}
}

// sendKeep sends a message with a reply keyboard and leaves older messages
// in the chat (used for Running and command results).
func (a *App) sendKeep(ctx context.Context, b *bot.Bot, chatID int64, text string, reply models.ReplyMarkup, parseMode models.ParseMode) *models.Message {
	params := &bot.SendMessageParams{
		ChatID:    chatID,
		Text:      text,
		ParseMode: parseMode,
	}
	if reply != nil {
		params.ReplyMarkup = reply
	}
	var msg *models.Message
	err := a.telegramCall(ctx, chatID, func() error {
		var sendErr error
		msg, sendErr = b.SendMessage(ctx, params)
		return sendErr
	})
	if err != nil || msg == nil {
		a.Log.Error("send menu", "err", err)
		return nil
	}
	return msg
}

func (a *App) deleteMessage(ctx context.Context, b *bot.Bot, chatID int64, messageID int) {
	if messageID == 0 {
		return
	}
	_ = a.telegramCall(ctx, chatID, func() error {
		_, err := b.DeleteMessage(ctx, &bot.DeleteMessageParams{
			ChatID:    chatID,
			MessageID: messageID,
		})
		return err
	})
}

func (a *App) deleteNavMessage(ctx context.Context, b *bot.Bot, chatID, userID int64) {
	st := a.getNav(userID)
	if st.messageID == 0 || st.chatID != chatID {
		return
	}
	a.deleteMessage(ctx, b, st.chatID, st.messageID)
	a.setMessageID(userID, chatID, 0)
}

func (a *App) getNav(userID int64) userMenu {
	a.navMu.Lock()
	defer a.navMu.Unlock()
	return a.nav[userID]
}

func (a *App) setLocation(userID int64, nodeID string, page int) {
	a.navMu.Lock()
	st := a.nav[userID]
	st.nodeID = nodeID
	st.page = page
	a.nav[userID] = st
	a.navMu.Unlock()
}

func (a *App) setMessageID(userID, chatID int64, messageID int) {
	a.navMu.Lock()
	st := a.nav[userID]
	st.chatID = chatID
	st.messageID = messageID
	a.nav[userID] = st
	a.navMu.Unlock()
}

func (a *App) setAwaiting(userID int64, v bool) {
	a.setAwaitingButton(userID, v, "")
}

func (a *App) setAwaitingButton(userID int64, v bool, buttonID string) {
	a.navMu.Lock()
	st := a.nav[userID]
	st.awaiting = v
	st.awaitingButtonID = buttonID
	a.nav[userID] = st
	a.navMu.Unlock()
}

func (a *App) getAwaitingButtonID(userID int64) string {
	a.navMu.Lock()
	defer a.navMu.Unlock()
	return a.nav[userID].awaitingButtonID
}

func (a *App) isAwaiting(userID int64) bool {
	return a.getNav(userID).awaiting
}

func (a *App) promptRunCommand(ctx context.Context, b *bot.Bot, chatID, userID int64) {
	a.setAwaiting(userID, true)
	st := a.getNav(userID)
	a.sendNav(ctx, b, chatID, userID, "Type your command and send it.", ResultReplyKeyboard(st.nodeID != "", true), "")
}

func (a *App) promptButtonInput(ctx context.Context, b *bot.Bot, chatID, userID int64, node *Node) {
	a.setAwaitingButton(userID, true, node.ID)
	placeholder := node.Prompt
	if len(placeholder) > 64 {
		placeholder = placeholder[:64]
	}
	forceReply := &models.ForceReply{
		ForceReply:            true,
		InputFieldPlaceholder: placeholder,
		Selective:             true,
	}
	a.sendNav(ctx, b, chatID, userID, node.Prompt, forceReply, "")
}

func (a *App) showConfirm(ctx context.Context, b *bot.Bot, chatID, userID int64, node *Node, input string) {
	a.confirmMu.Lock()
	a.confirms[userID] = confirmWait{
		buttonID: node.ID,
		input:    input,
		expires:  time.Now().Add(a.Cfg.ConfirmTTL.Duration),
	}
	a.confirmMu.Unlock()

	st := a.getNav(userID)
	hasBack := st.nodeID != ""
	prompt := fmt.Sprintf("Confirm: %s ?", node.Label())
	if input != "" {
		prompt = fmt.Sprintf("Confirm: %s (%s) ?", node.Label(), input)
	}
	a.sendNav(ctx, b, chatID, userID, prompt, ConfirmReplyKeyboard(hasBack, a.Cfg.EnableRunCommand), "")
}

func (a *App) consumeConfirm(userID int64) (string, string, bool) {
	a.confirmMu.Lock()
	defer a.confirmMu.Unlock()
	w, ok := a.confirms[userID]
	delete(a.confirms, userID)
	if !ok || !time.Now().Before(w.expires) {
		return "", "", false
	}
	return w.buttonID, w.input, true
}

func (a *App) clearConfirm(userID int64) {
	a.confirmMu.Lock()
	delete(a.confirms, userID)
	a.confirmMu.Unlock()
}

func (a *App) executeButton(ctx context.Context, b *bot.Bot, chatID int64, user *models.User, node *Node, input string) {
	if a.isTreeButton(node) {
		a.startTreeExplorer(ctx, b, chatID, user, node)
		return
	}

	def, ok := a.Registry.GetCaseInsensitive(node.Function)
	if !ok {
		a.showStatus(ctx, b, chatID, user.ID, fmt.Sprintf("Unknown function %q", node.Function))
		return
	}
	params := function.ButtonParams(node.Raw)
	if input != "" {
		if params == nil {
			params = make(map[string]string)
		}
		params["input"] = input
		if cmd, ok := params["command"]; ok {
			params["command"] = substituteInput(cmd, input)
		}
		if args, ok := params["args"]; ok {
			params["args"] = substituteInput(args, input)
		}
	}
	cmd, err := def.RenderRun(params)
	if err != nil {
		a.showStatus(ctx, b, chatID, user.ID, "Failed to build command: "+err.Error())
		return
	}

	timeout := a.Cfg.Timeout.Duration
	if node.Timeout > 0 {
		timeout = node.Timeout
	}
	workdir := a.Cfg.WorkDir
	if node.WorkDir != "" {
		workdir = node.WorkDir
	}
	env := map[string]string{}
	for k, v := range a.Cfg.Env {
		env[k] = v
	}
	for k, v := range node.Env {
		env[k] = v
	}

	label := node.Label()
	if input != "" {
		label = fmt.Sprintf("%s (%s)", label, input)
	}

	a.runScript(ctx, b, chatID, user.ID, node, executor.Spec{
		UserID:   user.ID,
		ButtonID: node.ID,
		Button:   node.Name,
		Command:  cmd,
		Shell:    a.Cfg.Shell,
		WorkDir:  workdir,
		Env:      env,
		Timeout:  timeout,
		MaxBytes: a.Cfg.MaxOutputBytes,
	}, label)
}

// runScript runs a button's command under a cancellable lease. Clicking the
// same button again stops this run, marks its "Running …" message as canceled,
// and drops its result, so accidental double-clicks never leave two scripts
// running or reporting.
func (a *App) runScript(ctx context.Context, b *bot.Bot, chatID, userID int64, node *Node, spec executor.Spec, label string) {
	key := runKey{userID: userID, buttonID: node.ID}
	lease, runCtx, previous := a.runs.start(ctx, key, label)
	defer a.runs.done(lease, key)

	// Turn the stale "Running …" line into an explicit cancellation record.
	if previous != nil && previous.statusID != 0 {
		a.markStatusCanceled(ctx, b, previous)
	}

	a.deleteNavMessage(ctx, b, chatID, userID)
	// No reply keyboard on purpose: Telegram refuses to edit messages that
	// were sent with one, and this message must be editable on cancellation.
	statusMsg := a.sendKeep(ctx, b, chatID, fmt.Sprintf("Running: %s …", label), nil, "")
	if statusMsg != nil {
		a.runs.setStatus(lease, key, chatID, statusMsg.ID)
	}

	res, err := a.Exec.Run(runCtx, spec)
	if !a.runs.current(lease, key) {
		// A newer click superseded this run; its result is intentionally dropped.
		return
	}
	a.deliverResult(ctx, b, chatID, userID, node, res, err)
}

// markStatusCanceled edits the superseded run's status message in place so the
// chat keeps a clear record of why that run stopped. If Telegram still refuses
// the edit, fall back to a fresh message with the same text.
func (a *App) markStatusCanceled(ctx context.Context, b *bot.Bot, prev *runLease) {
	text := fmt.Sprintf("Canceled by user: %s", prev.label)
	callErr := a.telegramCall(ctx, prev.chatID, func() error {
		_, err := b.EditMessageText(ctx, &bot.EditMessageTextParams{
			ChatID:    prev.chatID,
			MessageID: prev.statusID,
			Text:      text,
		})
		return err
	})
	if callErr == nil {
		return
	}
	a.Log.Warn("markStatusCanceled EditMessageText failed", "err", callErr)
	a.deleteMessage(ctx, b, prev.chatID, prev.statusID)
	a.sendKeep(ctx, b, prev.chatID, text, nil, "")
}

func substituteInput(templateStr, input string) string {
	if strings.Contains(templateStr, "{{.input}}") {
		return strings.ReplaceAll(templateStr, "{{.input}}", input)
	}
	if strings.Contains(templateStr, "%INPUT%") {
		return strings.ReplaceAll(templateStr, "%INPUT%", input)
	}
	if strings.Contains(templateStr, "$INPUT") {
		return strings.ReplaceAll(templateStr, "$INPUT", input)
	}
	return templateStr + " " + input
}

func (a *App) executeRawCommand(ctx context.Context, b *bot.Bot, chatID int64, user *models.User, command string) {
	node := &Node{Name: "Run Command", ID: "run-command"}
	env := map[string]string{}
	for k, v := range a.Cfg.Env {
		env[k] = v
	}

	a.runScript(ctx, b, chatID, user.ID, node, executor.Spec{
		UserID:   user.ID,
		ButtonID: node.ID,
		Button:   node.Name,
		Command:  command,
		Shell:    a.Cfg.Shell,
		WorkDir:  a.Cfg.WorkDir,
		Env:      env,
		Timeout:  a.Cfg.Timeout.Duration,
		MaxBytes: a.Cfg.MaxOutputBytes,
	}, "Run Command")
}

func (a *App) deliverResult(ctx context.Context, b *bot.Bot, chatID, userID int64, node *Node, res executor.Result, err error) {
	st := a.getNav(userID)
	view, viewErr := a.Index.BuildMenu(st.nodeID, st.page)
	if viewErr != nil {
		view, viewErr = a.Index.BuildMenu("", 0)
		if viewErr != nil {
			view = nil
		}
	}

	mode := node.Output
	if mode == "" {
		mode = a.Cfg.Output
	}

	var chunks []string
	isRaw := strings.EqualFold(mode, "raw") || strings.EqualFold(mode, "html")
	if isRaw && err == nil && res.ExitCode == 0 && !res.TimedOut {
		stdout := strings.TrimRight(res.Stdout, "\n")
		if stdout == "" {
			stdout = "<i>(empty output)</i>"
		}
		chunks = splitPlainChunks(stdout, telegramMaxMessageLen)
	} else {
		chunks = formatCommandResult(node, res, err)
		if len(chunks) == 0 {
			chunks = []string{buildResultHeader(node, res, err)}
		}
		if resultDelivery(mode, len(chunks), a.Cfg.MaxOutputMessages) {
			if a.sendResultDocument(ctx, b, chatID, node, res, err, view) {
				return
			}
		}
	}

	var lastID int
	for i, chunk := range chunks {
		params := &bot.SendMessageParams{
			ChatID:    chatID,
			Text:      chunk,
			ParseMode: models.ParseModeHTML,
		}
		if lastID != 0 {
			params.ReplyParameters = &models.ReplyParameters{MessageID: lastID}
		}
		if i == len(chunks)-1 && view != nil {
			params.ReplyMarkup = view.Reply
		}
		var msg *models.Message
		sendErr := a.telegramCall(ctx, chatID, func() error {
			var err error
			msg, err = b.SendMessage(ctx, params)
			return err
		})
		if sendErr != nil && isRaw {
			params.ParseMode = ""
			_ = a.telegramCall(ctx, chatID, func() error {
				var err error
				msg, err = b.SendMessage(ctx, params)
				return err
			})
		}
		if msg == nil {
			a.Log.Error("send result", "err", sendErr)
			break
		}
		lastID = msg.ID
	}
}

func (a *App) sendResultDocument(ctx context.Context, b *bot.Bot, chatID int64, node *Node, res executor.Result, err error, view *MenuBuild) bool {
	name, body := buildResultFile(node, res, err)
	params := &bot.SendDocumentParams{
		ChatID:  chatID,
		Caption: resultCaption(node, res, err),
	}
	if view != nil {
		params.ReplyMarkup = view.Reply
	}
	var msg *models.Message
	// Rebuild the reader on every attempt; a failed upload may have consumed it.
	sendErr := a.telegramCall(ctx, chatID, func() error {
		params.Document = &models.InputFileUpload{
			Filename: name,
			Data:     bytes.NewReader(body),
		}
		var err error
		msg, err = b.SendDocument(ctx, params)
		return err
	})
	if sendErr != nil || msg == nil {
		a.Log.Error("send result document", "err", sendErr)
		return false
	}
	return true
}
