// Package service is the service layer of blog.
package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	gconfig "github.com/Laisky/go-config/v2"
	gutils "github.com/Laisky/go-utils/v6"
	glog "github.com/Laisky/go-utils/v6/log"
	"github.com/Laisky/zap"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/Laisky/laisky-blog-graphql/internal/library/models"
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/dao"
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/dto"
	"github.com/Laisky/laisky-blog-graphql/internal/web/blog/model"
	blogoneapi "github.com/Laisky/laisky-blog-graphql/internal/web/blog/oneapi"
	"github.com/Laisky/laisky-blog-graphql/library/auth"
	mongoSDK "github.com/Laisky/laisky-blog-graphql/library/db/mongo"
	"github.com/Laisky/laisky-blog-graphql/library/jwt"
)

// Blog blog service
type Blog struct {
	logger glog.Logger
	dao    *dao.Blog
	oneapi *blogoneapi.Repo
}

// New new blog service
func New(ctx context.Context,
	logger glog.Logger,
	dao *dao.Blog,
	oneAPIRepo *blogoneapi.Repo,
) (*Blog, error) {
	b := &Blog{
		logger: logger,
		dao:    dao,
		oneapi: oneAPIRepo,
	}

	if b.oneapi != nil {
		if err := b.oneapi.Prepare(ctx); err != nil {
			return nil, errors.Wrap(err, "prepare oneapi sso repository")
		}
	} else if err := b.setupUserCols(ctx); err != nil {
		return nil, errors.Wrap(err, "setup mongo user collections")
	}

	return b, nil
}

// LoadPostTags load post tags
func (s *Blog) LoadPostTags(ctx context.Context) (tags []string, err error) {
	// get latest document
	docu := new(model.PostTags)
	if err = s.dao.PostTagsCol().
		FindOne(ctx, bson.D{},
			options.FindOne().SetSort(bson.D{{Key: fieldDocumentID, Value: -1}})).
		Decode(docu); err != nil {
		return nil, errors.Wrap(err, "get latest post tags")
	}

	return docu.Keywords, nil
}

// LoadPostSeries load post series
func (s *Blog) LoadPostSeries(ctx context.Context,
	id primitive.ObjectID, key string) (se []*model.PostSeries, err error) {
	if key, err = sanitizePostSeriesKey(key); err != nil {
		return nil, errors.Wrap(err, "sanitize post series key")
	}
	query := bson.D{}
	if !id.IsZero() {
		query = append(query, bson.E{Key: fieldDocumentID, Value: id})
	}

	if key != "" {
		query = append(query, bson.E{Key: "key", Value: key})
	}

	se = []*model.PostSeries{}
	cur, err := s.dao.GetPostSeriesCol().Find(ctx, query)
	if err != nil {
		return nil, errors.Wrap(err, "find series")
	}
	defer cur.Close(ctx) //nolint:errcheck

	if err = cur.All(ctx, &se); err != nil {
		return nil, errors.Wrap(err, "load series")
	}

	return
}

// LoadPosts load posts
func (s *Blog) LoadPosts(ctx context.Context,
	cfg *dto.PostCfg) (results []*model.Post, err error) {
	if cfg, err = sanitizePostCfg(cfg); err != nil {
		return nil, errors.Wrap(err, "sanitize post config")
	}
	logger := s.logger.With(
		zap.Int("page", cfg.Page), zap.Int("size", cfg.Size),
		zap.String("tag", cfg.Tag),
		zap.String("regexp", cfg.Regexp),
	)

	var query bson.D
	if query, err = s.makeQuery(ctx, cfg); err != nil {
		return nil, errors.Wrap(err, "try to make query got error")
	}

	// logger.Debug("load blog posts", zap.String("query", fmt.Sprint(query)))
	iter, err := s.dao.GetPostsCol().Find(ctx, query,
		options.Find().SetSort(bson.D{{Key: fieldDocumentID, Value: -1}}),
		options.Find().SetSkip(int64(cfg.Page*cfg.Size)),
		options.Find().SetLimit(int64(cfg.Size)),
	)
	if err != nil {
		return nil, errors.Wrap(err, "find posts")
	}

	results, err = s.filterPosts(ctx, cfg, iter)
	if err != nil {
		return nil, errors.Wrap(err, "filter")
	}

	logger.Debug("load posts done", zap.Int("n", len(results)))
	return results, nil
}

// LoadPostInfo load post info
func (s *Blog) LoadPostInfo(ctx context.Context) (*dto.PostInfo, error) {
	cnt, err := s.dao.GetPostsCol().EstimatedDocumentCount(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "try to count posts got error")
	}

	return &dto.PostInfo{
		Total: int(cnt),
	}, nil
}

func makeReader(cnt []byte) (reader io.Reader, err error) {
	if bytes.HasPrefix(cnt, []byte("gz::")) {
		cnt = cnt[4:]

		reader, err = gzip.NewReader(bytes.NewReader(cnt))
		if err != nil {
			return nil, errors.Wrap(err, "new gzip reader")
		}
	} else {
		reader = bytes.NewBuffer(cnt)
	}

	return reader, nil
}

// arweaveFileIDRegexp matches valid Arweave transaction IDs (43 Base64URL chars).
var arweaveFileIDRegexp = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// validateArweaveFileID ensures the file ID is a valid Arweave transaction ID
// to prevent SSRF and path traversal attacks.
func validateArweaveFileID(fileID string) error {
	if !arweaveFileIDRegexp.MatchString(fileID) {
		return errors.Errorf("invalid arweave file id %q", fileID)
	}
	return nil
}

// LoadPostHistory load post history by arweave file id
func (s *Blog) LoadPostHistory(ctx context.Context, fileID string, language models.Language) (*model.Post, error) {
	logger := gmw.GetLogger(ctx)

	if err := validateArweaveFileID(fileID); err != nil {
		return nil, errors.Wrap(err, "validate file id")
	}
	if err := s.requireRegisteredPostHistory(ctx, fileID); err != nil {
		return nil, errors.WithStack(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ario.laisky.com/"+fileID, nil)
	if err != nil {
		return nil, errors.Wrap(err, "new request")
	}

	resp, err := httpcli.Do(req) //nolint:bodyclose // closed via gutils.CloseWithLog below
	if err != nil {
		return nil, errors.Wrapf(err, "do request `%s`", req.URL.String())
	}
	defer gutils.CloseWithLog(resp.Body, logger)

	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("got status code `%d`", resp.StatusCode)
	}

	if resp.ContentLength > 1024*1024*10 { // 10M
		return nil, errors.Errorf("content too large")
	}

	cnt, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Wrap(err, "read all")
	}

	reader, err := makeReader(cnt)
	if err != nil {
		return nil, errors.Wrap(err, "get reader")
	}

	post := new(model.Post)
	err = json.NewDecoder(reader).Decode(post)
	if err != nil || post.Content == "" {
		// try legacy struct
		reader, err := makeReader(cnt)
		if err != nil {
			return nil, errors.Wrap(err, "get reader")
		}

		legacyPost := new(model.LegacyPost)
		if err = json.NewDecoder(reader).Decode(legacyPost); err != nil {
			return nil, errors.Wrap(err, "cannot decode post by legacy struct")
		}

		if post, err = legacyPost.Post(); err != nil {
			return nil, errors.Wrap(err, "convert legacy to current post format")
		}
	}

	if language != models.LanguageZhCn && post.I18N.EnUs.PostContent != "" {
		post.Content = post.I18N.EnUs.PostContent
		post.Title = post.I18N.EnUs.PostTitle
		post.Menu = post.I18N.EnUs.PostMenu
		post.Markdown = post.I18N.EnUs.PostMarkdown
	}

	return post, nil
}

func (s *Blog) makeQuery(ctx context.Context,
	cfg *dto.PostCfg) (query bson.D, err error) {
	s.logger.Debug("makeQuery",
		zap.String("name", cfg.Name),
		zap.String("tag", cfg.Tag),
		zap.String("regexp", cfg.Regexp),
	)
	query = bson.D{}
	if cfg.Name != "" {
		query = append(query, bson.E{
			Key:   fieldPostName,
			Value: strings.ToLower(url.QueryEscape(cfg.Name))})
	}

	if !cfg.ID.IsZero() {
		query = append(query, bson.E{Key: fieldDocumentID, Value: cfg.ID})
	}

	if cfg.Tag != "" {
		query = append(query, bson.E{Key: "post_tags", Value: cfg.Tag})
	}

	if cfg.Regexp != "" {
		query = append(query, bson.E{Key: "post_content", Value: primitive.Regex{
			Pattern: cfg.Regexp,
			Options: "im",
		}})
	}

	// "" means empty, nil means ignore
	if cfg.CategoryURL != nil {
		s.logger.Debug("post category", zap.String("category_url", *cfg.CategoryURL))
		if *cfg.CategoryURL == "" {
			query = append(query, bson.E{Key: fieldCategory, Value: nil})
		} else {
			var cate *model.Category
			if cate, err = s.LoadCategoryByURL(ctx, *cfg.CategoryURL); err != nil {
				s.logger.Error("try to load posts by category url got error",
					zap.Error(err),
					zap.String("category_url", *cfg.CategoryURL),
				)
			} else if cate != nil {
				s.logger.Debug("set post filter", zap.String(fieldCategory, cate.ID.Hex()))
				query = append(query, bson.E{Key: fieldCategory, Value: cate.ID})
			}
		}
	}

	s.logger.Debug("generate query", zap.String("query", fmt.Sprint(query)))
	return query, nil
}

// filterPosts reads posts from iter using ctx, applies filters from cfg,
// and returns the matched posts or any decoding error.
func (s *Blog) filterPosts(ctx context.Context,
	cfg *dto.PostCfg, iter *mongo.Cursor) (results []*model.Post, err error) {
	var (
		i18nFilter   = s.getI18NFilter(ctx, cfg.Language)
		lengthFilter = getContentLengthFilter(cfg.Length)
	)

	const defaultPostFilterCapacity = 64
	filters := [...]func(*model.Post) bool{
		// filters pipeline
		passwordFilter,
		hiddenFilter,
		i18nFilter,
		lengthFilter,
		defaultTypeFilter,
	}

	results = make([]*model.Post, 0, defaultPostFilterCapacity)
	for iter.Next(ctx) {
		post := &model.Post{}
		if err = iter.Decode(post); err != nil {
			return nil, errors.Wrap(err, "iter posts")
		}

		isValid := true
		for _, f := range filters {
			if !f(post) {
				isValid = false
				break
			}
		}

		if isValid {
			results = append(results, post)
		}
	}

	if err != nil {
		return nil, errors.WithStack(err)
	}
	return results, nil
}

const defaultPostType = "html"

func defaultTypeFilter(docu *model.Post) bool {
	if docu.Type == "" {
		docu.Type = defaultPostType
	}

	return true
}

// getI18NFilter replace content with specified language
func (s *Blog) getI18NFilter(ctx context.Context,
	language models.Language) func(*model.Post) bool {
	return func(p *model.Post) bool {
		logger := gmw.GetLogger(ctx).
			With(zap.String("language", language.String()),
				zap.String("post", p.ID.String()))

		// upgrade to new implementation
		// be noticed that p.Markdown could be empty!
		if p.Markdown != "" &&
			p.ModifiedAt.Before(time.Date(2024, 9, 23, 0, 0, 0, 0, time.UTC)) {
			p.Content = ParseMarkdown2HTMLWithLogger(logger, []byte(p.Markdown))
			p.Menu = ExtractMenu(p.Content)

			if p.I18N.EnUs.PostMarkdown != "" {
				p.I18N.EnUs.PostContent = ParseMarkdown2HTMLWithLogger(logger, []byte(p.I18N.EnUs.PostMarkdown))
				p.I18N.EnUs.PostMenu = ExtractMenu(p.I18N.EnUs.PostContent)
			}

			// save
			if _, err := s.dao.GetPostsCol().UpdateByID(ctx, p.ID, bson.M{
				mongoSet: bson.M{
					"modified_at":             gutils.Clock.GetUTCNow(),
					"content":                 p.Content,
					"menu":                    p.Menu,
					"i18n.en_us.post_content": p.I18N.EnUs.PostContent,
					"i18n.en_us.post_menu":    p.I18N.EnUs.PostMenu,
				},
			}); err != nil {
				logger.Error("try to update post got error", zap.Error(err))
			}
		}

		switch language {
		case models.LanguageZhCn:
			p.Language = models.LanguageZhCn.String()
		default: // en-us as default
			if p.I18N.EnUs.PostMarkdown != "" {
				p.Language = models.LanguageEnUs.String()
				p.Markdown = p.I18N.EnUs.PostMarkdown
				p.Title = p.I18N.EnUs.PostTitle

				if p.I18N.EnUs.PostContent == "" || p.I18N.EnUs.PostMenu == "" {
					p.I18N.EnUs.PostContent = ParseMarkdown2HTMLWithLogger(logger, []byte(p.Markdown))
					p.I18N.EnUs.PostMenu = ExtractMenu(p.I18N.EnUs.PostContent)

					// update post i18n content
					if _, err := s.dao.GetPostsCol().UpdateByID(ctx, p.ID, bson.M{
						mongoSet: bson.M{
							"i18n.en_us.post_content": p.I18N.EnUs.PostContent,
							"i18n.en_us.post_menu":    p.I18N.EnUs.PostMenu,
						},
					}); err != nil {
						logger.Error("try to update post got error", zap.Error(err))
					}
				}

				p.Content = p.I18N.EnUs.PostContent
				p.Menu = p.I18N.EnUs.PostMenu
			}
		}

		return true
	}
}

func hiddenFilter(docu *model.Post) bool {
	if docu.Hidden {
		docu.Markdown = "本文已被设置为隐藏" //nolint:gosmopolitan // intentional Chinese string
		docu.Content = "本文已被设置为隐藏"  //nolint:gosmopolitan // intentional Chinese string
	}

	return true
}

func passwordFilter(docu *model.Post) bool {
	if docu.Password != "" {
		docu.Content = "🔒本文已设置为加密"  //nolint:gosmopolitan // intentional Chinese string
		docu.Markdown = "🔒本文已设置为加密" //nolint:gosmopolitan // intentional Chinese string
	}

	return true
}

func getContentLengthFilter(length int) func(*model.Post) bool {
	return func(docu *model.Post) bool {
		if length > 0 { // 0 means full
			docu.Content = Truncate(docu.Content, length)
			docu.Markdown = Truncate(docu.Markdown, length)
		}
		return true
	}
}

// LoadUserByID load user by id
func (s *Blog) LoadUserByID(ctx context.Context, uid primitive.ObjectID) (user *model.User, err error) {
	s.logger.Debug("LoadUserByID", zap.String("user_id", uid.Hex()))
	if uid.IsZero() {
		return nil, errors.Errorf("uid is empty")
	}
	if s.oneapi != nil {
		user, err = s.oneapi.GetByBlogObjectID(ctx, uid)
		if err != nil {
			return nil, errors.Wrap(err, "load oneapi user by blog object id")
		}
		return user, nil
	}

	user = &model.User{}
	result := s.dao.GetUsersCol().FindOne(ctx, documentIDFilter{ID: uid})
	if err = result.Decode(user); err != nil {
		return nil, errors.Wrap(err, "decode user")
	}

	if user, err = s.EnsureUserUID(ctx, user); err != nil {
		return nil, errors.Wrap(err, "ensure user uid")
	}

	return user, nil
}

// LoadCategoryByID load category by id
func (s *Blog) LoadCategoryByID(ctx context.Context, cateid primitive.ObjectID) (cate *model.Category, err error) {
	s.logger.Debug("LoadCategoryByID", zap.String("cate_id", cateid.Hex()))
	if cateid.IsZero() {
		return cate, nil
	}

	cate = &model.Category{}
	if err = s.dao.GetCategoriesCol().
		FindOne(ctx, documentIDFilter{ID: cateid}).
		Decode(cate); err != nil {
		return nil, errors.Wrapf(err, "get category by id %s", cateid.Hex())
	}

	return cate, nil
}

// LoadAllCategories load all categories
func (s *Blog) LoadAllCategories(ctx context.Context) (cates []*model.Category, err error) {
	cates = []*model.Category{}
	cur, err := s.dao.GetCategoriesCol().Find(ctx, bson.D{})
	if err != nil {
		return nil, errors.Wrap(err, "find all categories")
	}

	if err = cur.All(ctx, &cates); err != nil {
		return nil, errors.Wrap(err, "load all categories")
	}

	return cates, nil
}

// LoadCategoryByName load category by name
func (s *Blog) LoadCategoryByName(ctx context.Context, name string) (cate *model.Category, err error) {
	if name, err = sanitizeRequiredText(name, maxCategoryNameLength, "category name"); err != nil {
		return nil, errors.Wrap(err, "sanitize category name")
	}

	cate = &model.Category{}
	if err := s.dao.GetCategoriesCol().
		FindOne(ctx, bson.D{{Key: "name", Value: name}}).
		Decode(cate); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, errors.Wrapf(err, "decode category %q", name)
	}

	return cate, nil
}

// LoadCategoryByURL load category by url
func (s *Blog) LoadCategoryByURL(ctx context.Context, url string) (cate *model.Category, err error) {
	if url, err = sanitizeOptionalText(url, maxCategoryURLLength, "category url"); err != nil {
		return nil, errors.Wrap(err, "sanitize category url")
	}
	if url == "" {
		return nil, nil //nolint:nilnil // empty URL means no category found, not an error
	}

	cate = &model.Category{}
	if err = s.dao.GetCategoriesCol().
		FindOne(ctx, bson.D{{Key: "url", Value: url}}).
		Decode(cate); err != nil {
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return nil, errors.Wrapf(err, "decode category %q", url)
		}
	}

	return cate, nil
}

// IsNameExists check if name exists
func (s *Blog) IsNameExists(ctx context.Context, name string) (bool, error) {
	if strings.TrimSpace(name) == "" {
		return false, errors.New("post name is empty")
	}

	n, err := s.dao.GetPostsCol().CountDocuments(ctx, postNameFilter{Name: name})
	if err != nil {
		s.logger.Error("try to count post_name got error", zap.Error(err))
		return false, errors.Wrapf(err, "try to count post_name `%s` got error", name)
	}

	return n != 0, nil
}

// NewPost insert new post
//   - title: post title
//   - name: post url
//   - md: post markdown content
//   - ptype: post type, markdown/slide
func (s *Blog) NewPost(ctx context.Context,
	authorID primitive.ObjectID, title, name, md, ptype string) (post *model.Post, err error) {
	logger := gmw.GetLogger(ctx).Named("blog_new_post")
	normalizedName, err := normalizePostNameForQuery(name)
	if err != nil {
		return nil, errors.Wrap(err, "sanitize post name")
	}
	normalizedTitle, err := sanitizePostTitle(title)
	if err != nil {
		return nil, errors.Wrap(err, "sanitize post title")
	}
	normalizedType, err := sanitizePostType(ptype)
	if err != nil {
		return nil, errors.Wrap(err, "sanitize post type")
	}

	if isExists, err := s.IsNameExists(ctx, normalizedName); err != nil {
		return nil, errors.Wrapf(err, "check post name `%s` exists", normalizedName)
	} else if isExists {
		return nil, errors.Errorf("post name `%v` already exists", normalizedName)
	}

	ts := gutils.Clock.GetUTCNow()
	p := &model.Post{
		Type:       normalizedType,
		Markdown:   md,
		Content:    ParseMarkdown2HTMLWithLogger(logger, []byte(md)),
		ModifiedAt: ts,
		CreatedAt:  ts,
		Title:      normalizedTitle,
		Name:       normalizedName,
		Status:     "publish",
		Author:     authorID,
	}
	p.Menu = ExtractMenu(p.Content)

	switch models.Language(p.Language) {
	case models.LanguageEnUs:
		p.I18N.EnUs.PostContent = p.Content
		p.I18N.EnUs.PostTitle = p.Title
		p.I18N.EnUs.PostMarkdown = p.Markdown
		p.I18N.EnUs.PostMenu = p.Menu
	default:
	}

	if gconfig.Shared.GetBool("dry") {
		logger.Info("insert post",
			zap.String("title", p.Title),
			zap.String("name", p.Name),
			// zap.String("markdown", p.Markdown),
			// zap.String("content", p.Content),
		)
	} else {
		// save to arweave
		if arFileId, err := s.dao.SaveToArweave(ctx, p); err != nil {
			logger.Error("try to save new post to arweave got error", zap.Error(err))
		} else {
			p.ArweaveId = slices.Insert(p.ArweaveId, 0, model.ArweaveHistoryItem{
				Time: p.ModifiedAt,
				Id:   arFileId,
			})
		}

		if _, err = s.dao.GetPostsCol().InsertOne(ctx, p); err != nil {
			return nil, errors.Wrap(err, "try to insert post got error")
		}
	}

	return p, nil
}

var supporttedTypes = map[string]struct{}{
	"markdown": {},
}

// UpdatePostCategory change blog post's category
func (s *Blog) UpdatePostCategory(ctx context.Context, name, category string) (p *model.Post, err error) {
	if name, err = normalizePostNameForQuery(name); err != nil {
		return nil, errors.Wrap(err, "sanitize post name")
	}
	if category, err = sanitizeRequiredText(category, maxCategoryNameLength, "category name"); err != nil {
		return nil, errors.Wrap(err, "sanitize category name")
	}
	c := new(model.Category)
	if err = s.dao.GetCategoriesCol().FindOne(ctx, bson.M{"name": category}).Decode(c); err != nil {
		return nil, errors.Wrapf(err, "load category `%s`", category)
	}

	p = new(model.Post)
	if err = s.dao.GetPostsCol().FindOne(ctx, postNameFilter{Name: name}).Decode(p); err != nil {
		return nil, errors.Wrapf(err, "load post by name `%s`", name)
	}

	if p.Category == c.ID {
		return p, nil
	}

	p.Category = c.ID
	if _, err = s.dao.GetPostsCol().UpdateByID(ctx, p.ID, bson.M{
		mongoSet: bson.M{
			fieldCategory: c.ID,
		},
	}); err != nil {
		return nil, errors.Wrapf(err, "update post `%s` category", p.Name)
	}

	s.logger.Info("updated post category", zap.String("post", p.Name), zap.String(fieldCategory, c.Name))
	return p, nil
}

func (s *Blog) UpdatePost(ctx context.Context, user *model.User,
	name string,
	title string,
	md string,
	typeArg string,
	language models.Language,
) (p *model.Post, err error) {
	logger := gmw.GetLogger(ctx).Named("blog_update_post")
	p = &model.Post{}
	if name, err = normalizePostNameForQuery(name); err != nil {
		return nil, errors.Wrap(err, "sanitize post name")
	}
	if title, err = sanitizePostTitle(title); err != nil {
		return nil, errors.Wrap(err, "sanitize post title")
	}
	typeArg, err = sanitizeRequiredText(typeArg, maxPostTagLength, "post type")
	if err != nil {
		return nil, errors.Wrap(err, "sanitize post type")
	}
	typeArg = strings.ToLower(typeArg)
	if _, ok := supporttedTypes[typeArg]; !ok {
		return nil, errors.Errorf("type `%v` not supportted", typeArg)
	}
	if err = s.dao.GetPostsCol().FindOne(ctx, postNameFilter{Name: name}).Decode(p); err != nil {
		if mongoSDK.NotFound(err) {
			return nil, errors.Wrap(err, "post not exists")
		}

		return nil, errors.Wrapf(err, "load post by name `%s`", name)
	}

	if p.Author != user.ID {
		return nil, errors.Errorf("post do not belong to this user")
	}

	p.ModifiedAt = gutils.Clock.GetUTCNow()
	p.Type = typeArg
	parsedMd := ParseMarkdown2HTMLWithLogger(logger, []byte(md))
	switch language {
	case models.LanguageZhCn:
		p.Title = title
		p.Markdown = md
		p.Content = parsedMd
		p.Menu = ExtractMenu(p.Content)
	case models.LanguageEnUs:
		p.I18N.UpdateAt = time.Now().UTC()
		p.I18N.EnUs.PostTitle = title
		p.I18N.EnUs.PostMarkdown = md
		p.I18N.EnUs.PostContent = parsedMd
		p.I18N.EnUs.PostMenu = ExtractMenu(p.I18N.EnUs.PostContent)
	default:
		return nil, errors.Errorf("language `%s` not supportted", language)
	}

	// save to arweave
	if arFileId, err := s.dao.SaveToArweave(ctx, p); err != nil {
		logger.Error("try to save updated post to arweave got error", zap.Error(err))
	} else {
		p.ArweaveId = slices.Insert(p.ArweaveId, 0, model.ArweaveHistoryItem{
			Time: p.ModifiedAt,
			Id:   arFileId,
		})
	}

	if _, err = s.dao.GetPostsCol().ReplaceOne(ctx, bson.M{fieldDocumentID: p.ID}, p); err != nil {
		return nil, errors.Wrap(err, "try to update post got error")
	}

	logger.Info("updated post", zap.String("post", p.Name), zap.String("user", user.Account))
	return p, nil
}

func (s *Blog) ValidateAndGetUser(ctx context.Context) (user *model.User, err error) {
	uc := &jwt.UserClaims{}
	signedSSO := false
	rawToken := bearerTokenFromContext(ctx)
	if rawToken != "" {
		parseErr := jwt.ParseSSOToken(rawToken, uc)
		if parseErr != nil {
			if err = auth.Instance.GetUserClaims(ctx, uc); err != nil {
				return nil, errors.Wrapf(err, "parse asymmetric sso token: %v", parseErr)
			}
		} else {
			signedSSO = true
			subject := strings.TrimSpace(uc.Subject)
			uid := strings.TrimSpace(uc.UID)
			if subject == "" || uid == "" || subject != uid {
				return nil, errors.New("sso token subject and uid must match")
			}
			if _, uuidErr := uuid.Parse(uid); uuidErr != nil {
				return nil, errors.Wrap(uuidErr, "parse sso token uid")
			}
		}
	} else if err = auth.Instance.GetUserClaims(ctx, uc); err != nil {
		return nil, errors.Wrap(err, "get user from token")
	}

	tokenUID := strings.TrimSpace(uc.UID)
	if tokenUID == "" {
		tokenUID = strings.TrimSpace(uc.Subject)
	}
	if tokenUID == "" {
		return nil, errors.New("token subject is empty")
	}

	legacyID, parseLegacyErr := primitive.ObjectIDFromHex(tokenUID)
	if parseLegacyErr != nil {
		if user, err = s.LoadUserByUID(ctx, tokenUID); err != nil {
			return nil, errors.Wrapf(err, "load user by uid `%s`", tokenUID)
		}
		return requireAuthenticatedUser(user, uc, signedSSO, s.oneapi != nil)
	}

	if user, err = s.LoadUserByID(ctx, legacyID); err != nil {
		return nil, errors.Wrapf(err, "load user `%s`", legacyID)
	}

	return requireAuthenticatedUser(user, uc, signedSSO, s.oneapi != nil)
}

// requireAuthenticatedUser prevents preserved legacy UID tokens from gaining
// OneAPI root authority merely because the authoritative store changed.
// Only a freshly issuer-signed OneAPI login can use root. Ordinary non-root
// and legacy-store sessions retain their existing compatibility.
func requireAuthenticatedUser(user *model.User, claims *jwt.UserClaims, signedSSO, oneAPIStore bool) (*model.User, error) {
	active, err := requireActiveUser(user)
	if err != nil {
		return nil, err
	}
	if oneAPIStore && active.Role == blogoneapi.RoleRootUser &&
		(!signedSSO || claims == nil || claims.AuthStore != jwt.SSOAuthStoreOneAPI || claims.UID != active.UID) {
		return nil, errors.WithStack(model.ErrInvalidCredentials)
	}
	return active, nil
}

// requireActiveUser returns the user only when its account may authenticate.
// It accepts a loaded user and returns ErrInvalidCredentials for inactive or missing users.
func requireActiveUser(user *model.User) (*model.User, error) {
	if !user.IsActive() {
		return nil, errors.WithStack(model.ErrInvalidCredentials)
	}
	return user, nil
}

// bearerTokenFromContext extracts the Bearer token from the current HTTP request.
// It accepts a request context and returns the trimmed token string when present.
func bearerTokenFromContext(ctx context.Context) string {
	gctx, ok := gmw.GetGinCtxFromStdCtx(ctx)
	if !ok || gctx == nil {
		return ""
	}

	header := strings.TrimSpace(gctx.GetHeader("Authorization"))
	if header == "" {
		return ""
	}
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 {
		return ""
	}
	if strings.ToLower(strings.TrimSpace(parts[0])) != "bearer" {
		return ""
	}

	return strings.TrimSpace(parts[1])
}
