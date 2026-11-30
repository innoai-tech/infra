package webapp

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/octohelm/courier/pkg/courierhttp/handler"
	"github.com/octohelm/x/logr"

	"github.com/innoai-tech/infra/pkg/http/basehref"
	"github.com/innoai-tech/infra/pkg/http/compress"
	"github.com/innoai-tech/infra/pkg/http/webapp/appconfig"
)

import (
	_ "github.com/innoai-tech/infra/pkg/http/webapp/etc"
)

// Server 承载前端构建产物并暴露静态站点服务。
type Server struct {
	// Env 应用环境名称
	Env string `flag:",omitzero"`
	// Ver 应用展示版本
	Ver string `flag:",omitzero"`
	// BaseHref 站点基础路径
	BaseHref string `flag:",omitzero"`
	// Config 前端运行时配置
	Config string `flag:",omitzero"`
	// DisableHistoryFallback 禁用 history fallback，仅用于纯静态页面
	DisableHistoryFallback bool `flag:",omitzero"`
	// DisableCSP 禁用 Content-Security-Policy
	DisableCSP bool `flag:",omitzero"`
	// Root 文件系统中托管的应用根目录
	Root string `flag:",omitzero"`
	// Addr Webapp 监听地址
	Addr string `flag:",omitzero,expose=http"`

	fs fs.FS

	svc *http.Server
}

// BindFS 绑定一个自定义文件系统作为静态资源来源。
func (s *Server) BindFS(f fs.FS) {
	s.fs = f
}

// SetDefaults 补齐基础运行默认值。
func (s *Server) SetDefaults() {
	if s.BaseHref == "" {
		s.BaseHref = "/"
	}

	if s.Addr == "" {
		s.Addr = ":80"
	}

	if s.Env == "" {
		s.Env = os.Getenv("ENV")
	}
}

// Init 初始化底层 HTTP server 和静态资源处理器。
func (s *Server) Init(ctx context.Context) error {
	if s.svc != nil {
		return nil
	}

	if s.fs == nil {
		s.fs = os.DirFS(s.Root)
		if _, err := fs.Stat(s.fs, "index.html"); err != nil {
			return fmt.Errorf("index.html not found in root dir %s: %w", s.Root, err)
		}
	}

	ac := appconfig.ParseAppConfig(s.Config)
	ac.LoadFromEnviron(os.Environ())

	s.svc = &http.Server{
		Addr:              s.Addr,
		ReadHeaderTimeout: 10 * time.Second,
		Handler: ServeFS(
			s.fs,
			WithAppEnv(s.Env),
			WithAppVersion(s.Ver),
			WithAppConfig(ac),
			WithBaseHref(s.BaseHref),
			DisableHistoryFallback(s.DisableHistoryFallback),
			DisableCSP(s.DisableCSP),
		),
	}

	return nil
}

// Serve 启动 HTTP 服务。
func (s *Server) Serve(ctx context.Context) error {
	if s.svc == nil {
		return nil
	}
	l := logr.FromContext(ctx)
	if s.Root != "" {
		l = l.WithValues("staticRoot", s.Root)
	}
	l.Info("serve on %s (%s/%s)", s.svc.Addr, runtime.GOOS, runtime.GOARCH)
	return s.svc.ListenAndServe()
}

// Shutdown 优雅关闭 HTTP 服务。
func (s *Server) Shutdown(ctx context.Context) error {
	return s.svc.Shutdown(ctx)
}

// OptFunc 修改静态资源服务选项。
type OptFunc func(o *opt)

// WithAppConfig 注入前端运行时配置。
func WithAppConfig(appConfig map[string]string) OptFunc {
	return func(o *opt) {
		o.appConfig = appConfig
	}
}

// WithAppEnv 注入应用环境标识。
func WithAppEnv(appEnv string) OptFunc {
	return func(o *opt) {
		o.appEnv = appEnv
	}
}

// WithAppVersion 注入应用版本。
func WithAppVersion(appVersion string) OptFunc {
	return func(o *opt) {
		o.appVersion = appVersion
	}
}

// WithBaseHref 设置站点基础路径。
func WithBaseHref(baseHref string) OptFunc {
	return func(o *opt) {
		o.baseHref = baseHref

		if !strings.HasSuffix(o.baseHref, "/") {
			o.baseHref = o.baseHref + "/"
		}
	}
}

// DisableHistoryFallback 控制是否禁用 SPA history fallback。
func DisableHistoryFallback(disableHistoryFallback bool) OptFunc {
	return func(o *opt) {
		o.disableHistoryFallback = disableHistoryFallback
	}
}

// DisableCSP 控制是否关闭默认的 iframe 安全头。
func DisableCSP(disableCSP bool) OptFunc {
	return func(o *opt) {
		o.disableCSP = disableCSP
	}
}

type opt struct {
	appEnv                 string
	appVersion             string
	appConfig              appconfig.AppConfig
	baseHref               string
	disableHistoryFallback bool
	disableCSP             bool

	processed sync.Map
}

func (o *opt) loadOrProcess(f fs.FS, path string, baseHref string) ([]byte, error) {
	fn, _ := o.processed.LoadOrStore(path+"?baseHref="+baseHref, func() ([]byte, error) {
		file, err := f.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil {
			return nil, err
		}

		data = bytes.ReplaceAll(data, []byte("__ENV__"), []byte(o.appEnv))
		data = bytes.ReplaceAll(data, []byte("__VERSION__"), []byte(o.appVersion))
		data = bytes.ReplaceAll(data, []byte("__APP_CONFIG__"), []byte(o.appConfig.String()))

		data = bytes.ReplaceAll(data, []byte("/__APP_BASE_HREF__/"), []byte(baseHref))
		data = bytes.ReplaceAll(data, []byte("__APP_BASE_HREF__"), []byte(baseHref))

		return data, nil
	})

	return fn.(func() ([]byte, error))()
}

func (o *opt) sendFile(f fs.FS, w http.ResponseWriter, r *http.Request, path string) {
	if strings.HasPrefix(path, "/") {
		path = path[1:]
	}

	data, err := o.loadOrProcess(f, path, o.resolveBaseHref(r.Header.Get(basehref.HeaderAppBaseHref)))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, bytes.NewBuffer(data)); err != nil {
	}
}

func (o *opt) staticFileHandler(f fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ext := path.Ext(r.URL.Path); ext != "" {
			w.Header().Set("Content-Type", mime.TypeByExtension(ext))
		}
		o.sendFile(f, w, r, r.URL.Path)
	})
}

func (o *opt) htmlHandler(f fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", mime.TypeByExtension(".html"))

		if !o.disableCSP {
			w.Header().Set("X-Frame-Options", "sameorigin")
		}

		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-XSS-Protection", "1; mode=block")

		requestPath := "index.html"

		if !o.disableHistoryFallback {
			o.sendFile(f, w, r, requestPath)
			return
		}

		requestPath = strings.Trim(r.URL.Path, "/")

		for _, suffix := range []string{".html", "/index.html"} {
			requestPath := requestPath + suffix

			if requestPath[0] == '/' {
				requestPath = requestPath[1:]
			}

			if _, err := fs.Stat(f, requestPath); err == nil {
				o.sendFile(f, w, r, requestPath)
				return
			}
		}

		writeErr(w, http.StatusNotFound, fmt.Errorf("`%s` not exists", requestPath))
	})
}

func (o *opt) resolveBaseHref(headerAppBaseHref string) string {
	baseHref := o.baseHref
	p := path.Clean(cmp.Or(headerAppBaseHref) + baseHref)
	if p == "/" {
		return "/"
	}
	return p + "/"
}

func (o *opt) build(optFns ...OptFunc) *opt {
	for i := range optFns {
		optFns[i](o)
	}
	return o
}

// ServeFS 基于给定文件系统创建静态站点处理器。
func ServeFS(f fs.FS, optFns ...OptFunc) http.Handler {
	o := (&opt{baseHref: "/"}).build(optFns...)

	html := o.htmlHandler(f)
	static := o.staticFileHandler(f)

	return handler.ApplyMiddlewares(
		compress.HandlerLevel(gzip.DefaultCompression),
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		baseHref := o.resolveBaseHref(r.Header.Get(basehref.HeaderAppBaseHref))

		if baseHref != "/" {
			if !strings.HasPrefix(r.URL.Path+"/", o.baseHref) {
				http.Redirect(w, r, path.Clean(o.baseHref+r.URL.EscapedPath()), http.StatusFound)
				return
			} else {
				r.URL.Path = strings.TrimPrefix(r.URL.Path, o.baseHref[0:len(o.baseHref)-1])
			}
		}

		upath := r.URL.Path
		if !strings.HasPrefix(upath, "/") {
			upath = "/" + upath
			r.URL.Path = upath
		}

		requestPath := path.Clean(upath)

		if requestPath == "/" {
			html.ServeHTTP(w, r)
			return
		}

		if ext := path.Ext(requestPath); ext != "" && mime.TypeByExtension(ext) != "" && ext != ".html" {
			switch requestPath {
			case "/favicon.ico":
				expires(w.Header(), 24*time.Hour)
			case "/sw.js":
			default:
				if ext != ".json" {
					expires(w.Header(), 30*24*time.Hour)
				}
			}
			static.ServeHTTP(w, r)
			return
		}
		html.ServeHTTP(w, r)
	}))
}

func expires(header http.Header, d time.Duration) {
	header.Set("Cache-Control", fmt.Sprintf("max-age=%d", d/time.Second))
}

func writeErr(w http.ResponseWriter, status int, err error) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(err.Error()))
}
