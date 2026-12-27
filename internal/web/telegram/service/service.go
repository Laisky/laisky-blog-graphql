// Package telegram is telegram server.
package service

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	gconfig "github.com/Laisky/go-config/v2"
	gutils "github.com/Laisky/go-utils/v6"
	"github.com/Laisky/zap"
	"github.com/google/uuid"
	tb "gopkg.in/telebot.v3"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/askuser"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dto"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/model"
)

var (
	_ Interface = new(Telegram)
)

type Interface interface {
	PleaseRetry(ctx context.Context, sender *tb.User, msg string)
	SendMsgToUser(uid int, msg string) (err error)
	SendPlainTextToUser(uid int, msg string) (err error)
	SendAlertToUser(ctx context.Context, uid int, msg string) error
	LoadAlertTypesByUser(ctx context.Context, u *model.MonitorUsers) (alerts []*model.AlertTypes, err error)
	LoadAlertTypes(ctx context.Context, cfg *dto.QueryCfg) (alerts []*model.AlertTypes, err error)
	LoadUsers(ctx context.Context, cfg *dto.QueryCfg) (users []*model.MonitorUsers, err error)
	LoadUsersByAlertType(ctx context.Context, a *model.AlertTypes) (users []*model.MonitorUsers, err error)
	ValidateTokenForAlertType(ctx context.Context, token, alertType string) (alert *model.AlertTypes, err error)
	LoadAlertCredentials(ctx context.Context, limit int) (alerts []*model.AlertTypes, complete bool, err error)
	SetAskUserService(svc *askuser.Service)
}

// Telegram client
type Telegram struct {
	stop        chan struct{}
	bot         *tb.Bot
	alertClient *http.Client
	alertDedup  AlertDedupStore
	userStats   *sync.Map

	monitorDao      *dao.Monitor
	telegramDao     *dao.Telegram
	UploadDao       *dao.Upload
	askUserTokenDao *dao.AskUserToken

	askUserService  *askuser.Service
	askUserRequests *sync.Map // map[int]uuid.UUID (MessageID -> RequestID)
	askUserSessions *sync.Map // map[int64]*askUserSession (Telegram UID -> session)

	// keyAuthenticator resolves the API key authenticator for keys users
	// send to the bot; nil uses mcpauth.Installed (see authenticator).
	keyAuthenticator func() *mcpauth.Authenticator
}

type userStat struct {
	user  *tb.User
	state int
	lastT time.Time
	data  map[string]string
}

// monitorIndexTimeout bounds making sure, at start, that the monitor indexes exist.
const monitorIndexTimeout = time.Minute

// New creates the telegram client. It first makes sure the monitor collections
// carry the indexes the alert lookups rely on, and fails if it cannot.
func New(ctx context.Context,
	monitorDao *dao.Monitor,
	telegramDao *dao.Telegram,
	uploadDao *dao.Upload,
	askUserTokenDao *dao.AskUserToken,
	token, api string,
) (*Telegram, error) {
	// A nil monitorDao has no storage to index.
	if monitorDao != nil {
		indexCtx, cancel := context.WithTimeout(ctx, monitorIndexTimeout)
		err := monitorDao.EnsureIndexes(indexCtx)
		cancel()
		if err != nil {
			return nil, errors.Wrap(err, "ensure monitor indexes")
		}
	}

	client := &http.Client{Timeout: time.Minute}
	bot, err := tb.NewBot(tb.Settings{
		Client: client,
		Token:  token,
		URL:    api,
		Poller: &tb.LongPoller{
			Timeout: 1 * time.Second,
		},
	})
	if err != nil {
		return nil, errors.Wrap(err, "new telegram bot")
	}

	tel := &Telegram{
		monitorDao:      monitorDao,
		telegramDao:     telegramDao,
		UploadDao:       uploadDao,
		askUserTokenDao: askUserTokenDao,
		stop:            make(chan struct{}),
		bot:             bot,
		alertClient:     client,
		userStats:       new(sync.Map),
		askUserRequests: new(sync.Map),
		askUserSessions: new(sync.Map),
	}

	// The optional semantic store has a bounded index preflight; failure
	// never changes ordinary bot startup and later alerts retry at a bounded rate.
	if monitorDao != nil && !gconfig.Shared.GetBool("settings.telegram.semantic_dedup.disabled") {
		store := dao.NewAlertDedup(monitorDao)
		prepareCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := store.Prepare(prepareCtx); err != nil {
			gmw.GetLogger(ctx).Warn("telegram alert dedup index unavailable; original alert delivery retained")
		}
		cancel()
		tel.alertDedup = store
	}

	if gutils.Contains(gconfig.Shared.GetStringSlice("tasks"), "telegram") {
		// if not enable telegram task,
		// do not consuming telegram events
		go bot.Start()

		tel.registerDefaultHandler(ctx)
		tel.registerMonitorHandler()
		tel.registerArweaveAliasHandler()
		tel.registerNotesSearchHandler()
		tel.registerUploadHandler(ctx)
		tel.registerAskUserHandler(ctx)

		go func() {
			select {
			case <-ctx.Done():
			case <-tel.stop:
			}
			bot.Stop()
		}()
	}

	// bot.Send(&tb.User{
	// 	ID: 861999008,
	// }, "yo")

	return tel, nil
}

func (s *Telegram) registerDefaultHandler(ctx context.Context) {
	logger := gmw.GetLogger(ctx)

	handler := func(tbctx tb.Context) error {
		m := tbctx.Message()
		logger.Debug("got message", zap.String("msg", m.Text), zap.Int64("sender", m.Sender.ID))

		// Check if it's a reply to an ask_user question
		if m.ReplyTo != nil {
			if reqID, ok := s.askUserRequests.Load(m.ReplyTo.ID); ok {
				logger.Debug("handling ask_user reply", zap.Int64("uid", m.Sender.ID))
				return s.handleAskUserAnswer(ctx, tbctx, reqID.(uuid.UUID), m.ReplyTo.ID)
			}
		}

		if session, ok := s.getAskUserSession(m.Sender.ID); ok {
			logger.Debug("handling ask_user fallback message",
				zap.Int64("uid", m.Sender.ID),
				zap.String("request_id", session.RequestID.String()))
			return s.handleAskUserAnswer(ctx, tbctx, session.RequestID, session.PromptMsgID)
		}

		if _, ok := s.userStats.Load(m.Sender.ID); ok {
			s.dispatcher(ctx, m)
			return nil
		}

		msg := "You have not enabled any commands yet. Please click the command list button on the left side of the input box to select the command you want to enable."

		if _, err := s.bot.Send(m.Sender, msg); err != nil {
			return errors.Wrapf(err, "send msg to %s", m.Sender.Username)
		}

		return nil
	}

	// start default handler
	s.bot.Handle(tb.OnText, handler)
	s.bot.Handle(tb.OnDocument, handler)
	s.bot.Handle(tb.OnPhoto, handler)
	s.bot.Handle(tb.OnVideo, handler)
}

// Stop stop telegram polling
func (s *Telegram) Stop() {
	s.stop <- struct{}{}
}

func (s *Telegram) dispatcher(ctx context.Context, msg *tb.Message) {
	logger := gmw.GetLogger(ctx)

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	us, ok := s.userStats.Load(msg.Sender.ID)
	if !ok {
		logger.Warn("user not found in userStats", zap.Int64("uid", msg.Sender.ID))
		return
	}

	switch us.(*userStat).state {
	case userWaitChooseMonitorCmd:
		s.monitorHandler(ctx, us.(*userStat), msg)
	case userWaitArweaveAliasCmd:
		s.arweaveAliasHandler(ctx, us.(*userStat), msg)
	case userWaitNotesSearchCmd:
		s.notesSearchHandler(ctx, us.(*userStat), msg)
	case userWaitUploadFile:
		s.uploadHandler(ctx, us.(*userStat), msg)
	case userWaitAuthToUploadFile:
		s.uploadAuthHandler(ctx, us.(*userStat), msg)
	case userWaitAskUserToken:
		s.askUserTokenHandler(ctx, us.(*userStat), msg)
	default:
		logger.Warn("unknown msg", zap.Int("user_state", us.(*userStat).state))
		if _, err := s.bot.Send(msg.Sender, "unknown msg, please retry"); err != nil {
			logger.Error("send msg by telegram", zap.Error(err))
		}
	}
}

// PleaseRetry echo retry
func (s *Telegram) PleaseRetry(ctx context.Context, sender *tb.User, msg string) {
	logger := gmw.GetLogger(ctx).Named("telegram_please_retry")
	logger.Warn("unknown msg", zap.String("msg", msg))
	if _, err := s.bot.Send(sender, "[Error] unknown msg, please retry"); err != nil {
		logger.Error("send msg by telegram", zap.Error(err))
	}
}

func (s *Telegram) SendMsgToUser(uid int, msg string) (err error) {
	_, err = s.bot.Send(&tb.User{ID: int64(uid)}, msg,
		&tb.SendOptions{
			ParseMode:             tb.ModeMarkdown,
			DisableWebPagePreview: true,
		},
	)
	if err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// SendPlainTextToUser sends msg to the Telegram user uid exactly as written,
// with no parse mode, so alert text from other systems is never reinterpreted
// as formatting. It returns the Telegram API error, if any.
func (s *Telegram) SendPlainTextToUser(uid int, msg string) (err error) {
	_, err = s.bot.Send(&tb.User{ID: int64(uid)}, msg,
		&tb.SendOptions{
			DisableWebPagePreview: true,
		},
	)
	if err != nil {
		return errors.WithStack(err)
	}
	return nil
}
