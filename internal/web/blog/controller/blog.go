// Package controller is the resolver of graphql.
package controller

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	ginMw "github.com/Laisky/gin-middlewares/v7"
	gutils "github.com/Laisky/go-utils/v6"
	"github.com/Laisky/zap"
	jwtLib "github.com/golang-jwt/jwt/v5"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/Laisky/laisky-blog-graphql/internal/library/models"
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/dto"
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/service"
	"github.com/Laisky/laisky-blog-graphql/library"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

// PostResolver post resolver
type PostResolver struct {
	svc *service.Blog
}

type ArweaveItemResolver struct {
}

// PostSeriesResolver post series resolver
type PostSeriesResolver struct {
	svc *service.Blog
}

// UserResolver user resolver
type UserResolver struct {
	svc *service.Blog
}

// QueryResolver query resolver
type QueryResolver struct {
	svc *service.Blog
}

// MutationResolver mutation resolver
type MutationResolver struct {
	svc *service.Blog
}

// NewQueryResolver new query resolver
func NewQueryResolver(svc *service.Blog) QueryResolver {
	return QueryResolver{
		svc: svc,
	}
}

// NewMutationResolver new mutation resolver
func NewMutationResolver(
	svc *service.Blog,
) *MutationResolver {
	return &MutationResolver{
		svc: svc,
	}
}

// Blog blog resolver
type Blog struct {
	PostResolver        *PostResolver
	PostSeriesResolver  *PostSeriesResolver
	UserResolver        *UserResolver
	ArweaveItemResolver *ArweaveItemResolver
}

func New(svc *service.Blog) *Blog {
	return &Blog{
		PostResolver: &PostResolver{
			svc: svc,
		},
		PostSeriesResolver: &PostSeriesResolver{
			svc: svc,
		},
		UserResolver: &UserResolver{
			svc: svc,
		},
	}
}

// =====================================
// query resolver
// =====================================

func (r *QueryResolver) BlogPostInfo(ctx context.Context) (*dto.PostInfo, error) {
	return r.svc.LoadPostInfo(ctx)
}

func (r *QueryResolver) BlogPostHistory(ctx context.Context, fileID string, language models.Language) (*model.Post, error) {
	return r.svc.LoadPostHistory(ctx, fileID, language)
}

func (r *QueryResolver) WhoAmI(ctx context.Context) (*model.User, error) {
	logger := ginMw.GetLogger(ctx).Named("who_am_i")
	user, err := r.svc.ValidateAndGetUser(ctx)
	if err != nil {
		logger.Debug("user invalidate", zap.Error(err))
		return nil, errors.WithStack(err)
	}

	return user, nil
}

func (r *QueryResolver) GetBlogPostSeries(ctx context.Context,
	page *models.Pagination,
	key string,
) ([]*model.PostSeries, error) {
	se, err := r.svc.LoadPostSeries(ctx, primitive.NilObjectID, key)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	return se, nil
}

func (r *QueryResolver) BlogTags(ctx context.Context) ([]string, error) {
	return r.svc.LoadPostTags(ctx)
}

func (r *QueryResolver) BlogPosts(ctx context.Context,
	page *models.Pagination,
	tag string,
	categoryURL *string,
	length int,
	name string,
	regexp string,
	language models.Language,
) ([]*model.Post, error) {
	cfg := &dto.PostCfg{
		Page:        page.Page,
		Size:        page.Size,
		Length:      length,
		Tag:         tag,
		Regexp:      regexp,
		CategoryURL: categoryURL,
		Name:        name,
		Language:    language,
	}
	results, err := r.svc.LoadPosts(ctx, cfg)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	return results, nil
}
func (r *QueryResolver) BlogPostCategories(ctx context.Context) ([]*model.Category, error) {
	return r.svc.LoadAllCategories(ctx)
}

var (
	markdownImgRe = regexp.MustCompile(`!\[[^\]]*\]\((.*)\)`)
)

func (r *QueryResolver) BlogTwitterCard(ctx context.Context,
	name string, language models.Language) (string, error) {
	name = strings.Trim(name, " /")
	posts, err := r.svc.LoadPosts(ctx, &dto.PostCfg{
		Name:     name,
		Language: language,
	})
	if err != nil {
		return "", errors.Wrapf(err, "load posts `%s`", name)
	}
	if len(posts) == 0 {
		return "", errors.Errorf("cannot find post by name `%s`", name)
	}

	p := posts[0]

	title := p.Title
	var imgURL string
	if matched := markdownImgRe.FindStringSubmatch(p.Markdown); len(matched) == 2 {
		imgURL = matched[1]
	}

	// use english title if exists
	if len(p.I18N.EnUs.PostTitle) > 0 {
		title = p.I18N.EnUs.PostTitle
		if matched := markdownImgRe.FindStringSubmatch(p.I18N.EnUs.PostMarkdown); len(matched) == 2 {
			imgURL = matched[1]
		}
	}

	return r.blogTwitterCardFormat(title, imgURL, name), nil
}

func (r *QueryResolver) blogTwitterCardFormat(title, imgURL, name string) string {
	return fmt.Sprintf(gutils.Dedent(`
		<meta name="twitter:card" content="summary_large_image">
		<meta name="twitter:title" content="%s">
		<meta name="twitter:image" content="%s">
		<meta name="twitter:site" content="https://blog.laisky.com/p/%s/">`),
		html.EscapeString(title),
		html.EscapeString(imgURL),
		html.EscapeString(name))
}

func (r *QueryResolver) BlogComments(ctx context.Context,
	postName string,
	page *models.Pagination,
	sort *models.Sort) ([]*models.Comment, error) {
	return r.svc.BlogComments(ctx, postName, page, sort)
}

func (r *QueryResolver) BlogCommentCount(ctx context.Context, postName string) (int, error) {
	return r.svc.BlogCommentCount(ctx, postName)
}

// ----------------
// blog resolver
// ----------------

func (r *PostResolver) ID(ctx context.Context,
	obj *model.Post) (string, error) {
	return obj.ID.Hex(), nil
}
func (r *PostResolver) CreatedAt(ctx context.Context,
	obj *model.Post) (*library.Datetime, error) {
	return library.NewDatetimeFromTime(obj.CreatedAt), nil
}
func (r *PostResolver) ModifiedAt(ctx context.Context,
	obj *model.Post) (*library.Datetime, error) {
	return library.NewDatetimeFromTime(obj.ModifiedAt), nil
}
func (r *PostResolver) Author(ctx context.Context,
	obj *model.Post) (*model.User, error) {
	return r.svc.LoadUserByID(ctx, obj.Author)
}
func (r *PostResolver) Category(ctx context.Context,
	obj *model.Post) (*model.Category, error) {
	return r.svc.LoadCategoryByID(ctx, obj.Category)
}
func (r *PostResolver) Type(ctx context.Context,
	obj *model.Post) (models.BlogPostType, error) {
	switch obj.Type {
	case models.BlogPostTypeMarkdown.String():
		return models.BlogPostTypeMarkdown, nil
	case models.BlogPostTypeSlide.String():
		return models.BlogPostTypeSlide, nil
	case models.BlogPostTypeHTML.String():
		return models.BlogPostTypeHTML, nil
	}

	return "", errors.Errorf("unknown blog post type: `%+v`", obj.Type)
}
func (r *PostResolver) Language(ctx context.Context,
	obj *model.Post) (models.Language, error) {
	if gutils.Contains(models.AllLanguage, models.Language(obj.Language)) {
		return models.Language(obj.Language), nil
	}

	return "", errors.Errorf("unknown language: %q", obj.Language)
}
func (r *PostResolver) AllLanguages(ctx context.Context,
	obj *model.Post) (allLangs []models.Language, err error) {
	allLangs = append(allLangs, models.LanguageZhCn)
	if obj.I18N.EnUs.PostMarkdown != "" {
		allLangs = append(allLangs, models.LanguageEnUs)
	}

	return allLangs, nil
}
func (r *ArweaveItemResolver) Time(ctx context.Context, obj *model.ArweaveHistoryItem) (*library.Datetime, error) {
	return library.NewDatetimeFromTime(obj.Time), nil
}

func (r *PostSeriesResolver) Posts(ctx context.Context,
	obj *model.PostSeries) (posts []*model.Post, err error) {
	logger := ginMw.GetLogger(ctx).Named("post_series_posts")
	se, err := r.svc.LoadPostSeries(ctx, obj.ID, "")
	if err != nil {
		return nil, errors.WithStack(err)
	}

	if len(se) == 0 {
		return nil, errors.Errorf("notfound")
	}

	for _, postID := range se[0].Posts {
		ps, err := r.svc.LoadPosts(ctx, &dto.PostCfg{ID: postID})
		if err != nil {
			logger.Error("load posts", zap.Error(err), zap.String("id", postID.Hex()))
			continue
		}

		posts = append(posts, ps...)
	}

	return posts, nil
}
func (r *PostSeriesResolver) Children(ctx context.Context,
	obj *model.PostSeries) ([]*model.PostSeries, error) {
	var ss []*model.PostSeries
	for _, sid := range obj.Chidlren {
		se, err := r.svc.LoadPostSeries(ctx, sid, "")
		if err != nil {
			return nil, errors.Wrapf(err, "load post series `%s`", sid.Hex())
		}

		ss = append(ss, se...)
	}

	return ss, nil
}

func (r *UserResolver) ID(ctx context.Context,
	obj *model.User) (string, error) {
	user, err := r.svc.EnsureUserUID(ctx, obj)
	if err != nil {
		return "", errors.Wrap(err, "ensure user uid")
	}

	return user.UID, nil
}

// =====================================
// mutations
// =====================================

// UserLogin authenticates a user through the SSO login flow.
// It accepts credentials, an optional Turnstile token, and an optional TOTP code, returning a JWT response.
func (r *MutationResolver) UserLogin(ctx context.Context,
	account string, password string, turnstileToken *string, totpCode *string) (*models.BlogLoginResponse, error) {
	attempt, err := admitAuthRequest(ctx, turnstileToken, loginFlow(account))
	if err != nil {
		return nil, turnstileGateError(err)
	}
	defer attempt.finish()

	return r.loginWithPassword(ctx, attempt, account, password, totpCode)
}

// UserLoginWithEmailCode authenticates a user with an emailed verification code.
// It accepts account, email code, and optional Turnstile token, returning a JWT response.
func (r *MutationResolver) UserLoginWithEmailCode(ctx context.Context,
	account string, emailCode string, turnstileToken *string) (*models.BlogLoginResponse, error) {
	attempt, err := admitAuthRequest(ctx, turnstileToken, loginFlow(account))
	if err != nil {
		return nil, turnstileGateError(err)
	}
	defer attempt.finish()

	logger := ginMw.GetLogger(ctx).Named("user_login_email_code")
	if err := validateInputLength(100, account, emailCode); err != nil {
		logger.Debug("email code login validation failed",
			zap.Int("account_len", utf8.RuneCountInString(account)),
			zap.Int("email_code_len", utf8.RuneCountInString(emailCode)),
		)
		return nil, errors.Wrap(err, "validate input length")
	}

	user, err := r.svc.ValidateEmailCodeLogin(ctx, account, emailCode)
	if err != nil {
		clientErr, countsAsFailure := credentialFailure(ctx, "email_code", err)
		if countsAsFailure {
			attempt.failed(model.RejectedIdentity(err))
		}
		return nil, clientErr
	}

	response, responseErr := r.newLoginResponse(ctx, user)
	if responseErr != nil {
		return nil, responseErr
	}
	attempt.succeeded(user.RiskIdentity())
	return response, nil
}

// UserRequestEmailCode sends a one-time SSO email verification code.
// It accepts the target account, code purpose, and optional Turnstile token, returning a generic status message.
func (r *MutationResolver) UserRequestEmailCode(ctx context.Context,
	account string, purpose string, turnstileToken *string) (*models.UserEmailCodeResponse, error) {
	purpose = strings.TrimSpace(strings.ToLower(purpose))
	var flow authFlow
	switch purpose {
	case model.EmailVerificationPurposeRegister:
		flow = registerFlow(account)
	case model.EmailVerificationPurposeLogin:
		flow = loginFlow(account)
	default:
		return nil, errors.Errorf("unsupported email verification purpose %q", purpose)
	}
	attempt, err := admitAuthRequest(ctx, turnstileToken, flow)
	if err != nil {
		return nil, turnstileGateError(err)
	}
	defer attempt.finish()

	logger := ginMw.GetLogger(ctx).Named("user_request_email_code")
	if err := validateInputLength(100, account, purpose); err != nil {
		logger.Debug("email code request validation failed",
			zap.Int("account_len", utf8.RuneCountInString(account)),
			zap.Int("purpose_len", utf8.RuneCountInString(purpose)),
		)
		return nil, errors.Wrap(err, "validate input length")
	}
	if err := r.svc.RequestEmailVerificationCode(ctx, account, purpose); err != nil {
		if purpose == model.EmailVerificationPurposeLogin {
			return nil, maskLoginError(err)
		}
		return nil, errors.Wrap(err, "request email verification code")
	}

	return &models.UserEmailCodeResponse{
		Msg: "If the account can use this flow, a verification code has been sent.",
	}, nil
}

// UserRegister registers a user with an email account and password.
// It accepts account details, a legacy captcha value, an optional Turnstile token, and an email verification code, returning an instruction message.
func (r *MutationResolver) UserRegister(ctx context.Context,
	account string, password string, displayName string, captcha string, turnstileToken *string, emailCode string) (
	*models.UserRegisterResponse, error) {
	logger := ginMw.GetLogger(ctx).Named("user_register")
	if err := validateInputLength(100, account, password, displayName, emailCode); err != nil {
		logger.Debug("user register validation failed",
			zap.Int("account_len", utf8.RuneCountInString(account)),
			zap.Int("password_len", utf8.RuneCountInString(password)),
			zap.Int("display_name_len", utf8.RuneCountInString(displayName)),
			zap.Int("email_code_len", utf8.RuneCountInString(emailCode)),
			zap.Int("captcha_len", utf8.RuneCountInString(captcha)),
		)
		return nil, err
	}
	if err := validateInputLength(500, captcha); err != nil {
		logger.Debug("user register captcha validation failed",
			zap.Int("captcha_len", utf8.RuneCountInString(captcha)),
		)
		return nil, err
	}
	attempt, err := admitAuthRequest(ctx, turnstileToken, registerFlow(account))
	if err != nil {
		return nil, turnstileGateError(err)
	}
	defer attempt.finish()
	user, err := r.svc.UserRegister(ctx, account, password, displayName, emailCode)
	if err != nil {
		// Only a rejected code is a guess; policy and storage errors are not.
		if errors.Is(err, model.ErrInvalidEmailVerificationCode) {
			logger.Debug("registration email code rejected", zap.String("class", "invalid_email_code"))
			attempt.failed("")
			return nil, errors.WithStack(model.ErrInvalidEmailVerificationCode)
		}
		if errors.Is(err, model.ErrLoginUnavailable) {
			logger.Error("registration email code could not be evaluated", zap.String("class", "unavailable"), zap.Error(err))
			return nil, errors.WithStack(model.ErrLoginUnavailable)
		}
		return nil, errors.Wrap(err, "register user")
	}
	attempt.succeeded(user.RiskIdentity())

	return &models.UserRegisterResponse{
		Msg: fmt.Sprintf("account `%s` verified and created; you can sign in now", html.EscapeString(account)),
	}, nil
}

func (r *MutationResolver) UserActive(ctx context.Context, token string) (*models.UserActiveResponse, error) {
	// FIXME
	return nil, errors.Errorf("notimplement")
}

func (r *MutationResolver) UserResendActiveEmail(ctx context.Context,
	account string) (*models.UserResendActiveEmailResponse, error) {
	// FIXME
	return nil, errors.Errorf("notimplement")
}

// BlogCreatePost publishes a new post for an authenticated administrator.
// It accepts post content and language and returns the published post or an authorization error.
func (r *MutationResolver) BlogCreatePost(ctx context.Context,
	newpost models.NewBlogPost,
	language models.Language,
) (*model.Post, error) {
	logger := ginMw.GetLogger(ctx).Named("blog_create_post")
	user, err := r.svc.ValidateAndGetUser(ctx)
	if err != nil {
		logger.Debug("user invalidate", zap.Error(err))
		return nil, errors.WithStack(err)
	}
	if !user.IsAdmin() {
		return nil, errors.New("blog publishing requires an administrator")
	}

	newpost.Language = language
	if newpost.Title == nil ||
		newpost.Markdown == nil {
		return nil, errors.Errorf("title & markdown must set")
	}

	return r.svc.NewPost(ctx,
		user.ID,
		*newpost.Title,
		newpost.Name,
		*newpost.Markdown,
		newpost.Type.String())
}

// loginWithPassword authenticates a user with password and optional TOTP code.
// It accepts credentials and returns a signed JWT response when authentication succeeds.
func (r *MutationResolver) loginWithPassword(ctx context.Context,
	attempt *authAttempt,
	account string,
	password string,
	totpCode *string,
) (resp *models.BlogLoginResponse, err error) {
	logger := ginMw.GetLogger(ctx).Named("blog_login")
	if err := validateInputLength(100, account, password); err != nil {
		logger.Debug("blog login validation failed",
			zap.Int("account_len", utf8.RuneCountInString(account)),
			zap.Int("password_len", utf8.RuneCountInString(password)),
		)
		return nil, errors.Wrap(err, "validate input length")
	}

	var user *model.User
	if user, err = r.svc.ValidateLogin(ctx, account, password); err != nil {
		clientErr, countsAsFailure := credentialFailure(ctx, "password", err)
		if countsAsFailure {
			attempt.failed(model.RejectedIdentity(err))
		}
		return nil, clientErr
	}

	code := ""
	if totpCode != nil {
		code = strings.TrimSpace(*totpCode)
	}

	// The password is verified at this point. When the account has TOTP enabled
	// but no code was supplied, ask the client to prompt for it as a second
	// step. This branch is only reachable after a correct password, so it does
	// not disclose TOTP status to callers that have not authenticated. It is not
	// a failed attempt, so it does not count toward the risk failure counter.
	if user.TOTPEnabled && code == "" {
		return nil, errors.WithStack(model.ErrTOTPRequired)
	}

	if err = r.svc.ValidateTOTPCode(ctx, user, code); err != nil {
		attempt.failed(user.RiskIdentity())
		return nil, maskLoginError(model.ErrInvalidCredentials)
	}

	response, responseErr := r.newLoginResponse(ctx, user)
	if responseErr != nil {
		return nil, responseErr
	}
	attempt.succeeded(user.RiskIdentity())
	return response, nil
}

// newLoginResponse signs an SSO JWT for a validated user.
// It accepts a context and user, returning the GraphQL login response. Failures
// here are infrastructure failures after the credentials were accepted, so they
// are logged with their cause and reported to the client as ErrLoginUnavailable.
func (r *MutationResolver) newLoginResponse(ctx context.Context, user *model.User) (*models.BlogLoginResponse, error) {
	resp, err := r.signLoginResponse(ctx, user)
	if err != nil {
		ginMw.GetLogger(ctx).Named("sso_login").Error("issue sso token after successful authentication",
			zap.String("class", "unavailable"),
			zap.Error(err),
		)
		return nil, errors.WithStack(model.ErrLoginUnavailable)
	}
	return resp, nil
}

// signLoginResponse hydrates the stable UID and signs the SSO JWT.
// It accepts a context and user, returning the GraphQL login response.
func (r *MutationResolver) signLoginResponse(ctx context.Context, user *model.User) (*models.BlogLoginResponse, error) {
	user, err := r.svc.EnsureUserUID(ctx, user)
	if err != nil {
		return nil, errors.Wrap(err, "ensure user uid")
	}

	authStore := jwt.SSOAuthStoreMongo
	if user.OneAPIID > 0 {
		authStore = jwt.SSOAuthStoreOneAPI
	}
	uc := &jwt.UserClaims{
		RegisteredClaims: jwtLib.RegisteredClaims{
			ID:        gutils.UUID7(),
			Subject:   user.UID,
			Issuer:    jwt.SSOIssuer,
			IssuedAt:  jwtLib.NewNumericDate(gutils.Clock.GetUTCNow()),
			ExpiresAt: jwtLib.NewNumericDate(gutils.Clock.GetUTCNow().Add(jwt.SSOTokenTTL)),
		},
		Username:    user.Account,
		DisplayName: user.Username,
		UID:         user.UID,
		AuthStore:   authStore,
	}

	token, signErr := jwt.SignSSOToken(uc)
	if signErr != nil {
		return nil, errors.Wrap(signErr, "sign sso token")
	}

	return &models.BlogLoginResponse{
		User:  user,
		Token: token,
	}, nil
}

// BlogAmendPost applies administrator category curation or author-owned content amendments.
// It accepts the requested post changes and language and returns the amended post or an authorization error.
func (r *MutationResolver) BlogAmendPost(ctx context.Context,
	post models.NewBlogPost,
	language models.Language,
) (*model.Post, error) {
	logger := ginMw.GetLogger(ctx).Named("blog_amend_post")
	user, err := r.svc.ValidateAndGetUser(ctx)
	if err != nil {
		logger.Debug("user invalidate", zap.Error(err))
		return nil, errors.WithStack(err)
	}
	if !user.IsAdmin() {
		return nil, errors.New("blog publishing requires an administrator")
	}

	post.Language = language
	if post.Name == "" {
		return nil, errors.Errorf("title & name cannot be empty")
	}

	// only update category
	if post.Category != nil {
		return r.svc.UpdatePostCategory(ctx, post.Name, *post.Category)
	}

	if post.Title == nil ||
		post.Markdown == nil ||
		post.Type == nil {
		return nil, errors.Errorf("title & markdown & type must set")
	}

	// update post content
	return r.svc.UpdatePost(ctx,
		user,
		post.Name,
		*post.Title,
		*post.Markdown,
		post.Type.String(),
		post.Language,
	)
}

func (r *MutationResolver) BlogCreateComment(ctx context.Context, postName string, content string, authorName string, authorEmail string, authorWebsite *string, parentID *string) (*models.Comment, error) {
	return r.svc.BlogCreateComment(ctx, postName, content, authorName, authorEmail, authorWebsite, parentID)
}

func (r *MutationResolver) BlogToggleCommentLike(ctx context.Context, commentID string) (*models.Comment, error) {
	return r.svc.BlogToggleCommentLike(ctx, commentID)
}

func (r *MutationResolver) BlogApproveComment(ctx context.Context, commentID string) (*models.Comment, error) {
	return r.svc.BlogApproveComment(ctx, commentID)
}

func (r *MutationResolver) BlogDeleteComment(ctx context.Context, commentID string) (*models.Comment, error) {
	return r.svc.BlogDeleteComment(ctx, commentID)
}
