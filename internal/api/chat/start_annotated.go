//go:build ignore

// 本文件是 start.go 的带注释副本，供学习和代码阅读使用。
//
// 保留 build tag 的原因：它与 start.go 位于同一个包，并重复定义了 Config、Start
// 和 SetChatRoute。若参与正常构建，Go 编译器会报“重复定义”。
package chat

import (
	// 标准库：管理 Context、HTTP Server、系统信号和优雅退出超时。
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	// Gin 负责 HTTP 路由；chatmw 是本项目的 Chat API 鉴权中间件。
	"github.com/gin-gonic/gin"
	chatmw "github.com/openimsdk/chat/internal/api/mw"
	"github.com/openimsdk/chat/internal/api/util"

	// 项目配置、OpenIM 调用器、服务发现及 Etcd 配置热更新。
	"github.com/openimsdk/chat/pkg/common/config"
	"github.com/openimsdk/chat/pkg/common/imapi"
	"github.com/openimsdk/chat/pkg/common/kdisc"
	disetcd "github.com/openimsdk/chat/pkg/common/kdisc/etcd"

	// Chat/Admin 的 gRPC 客户端，以及公共错误、中间件、运行环境工具。
	adminclient "github.com/openimsdk/chat/pkg/protocol/admin"
	chatclient "github.com/openimsdk/chat/pkg/protocol/chat"
	"github.com/openimsdk/tools/discovery/etcd"
	"github.com/openimsdk/tools/errs"
	"github.com/openimsdk/tools/mw"
	"github.com/openimsdk/tools/system/program"
	"github.com/openimsdk/tools/utils/datautil"
	"github.com/openimsdk/tools/utils/runtimeenv"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Config 是 Chat API 的启动配置集合。
//
// 这些字段由 pkg/common/cmd/chat_api.go 从多个 YAML 文件加载；Redis 虽然在本文件
// 中未直接使用，仍随 API 配置一并传入，供相关业务依赖或配置管理使用。
type Config struct {
	ApiConfig config.API       // HTTP 监听端口等 API 配置。
	Discovery config.Discovery // 服务发现配置和 Chat/Admin RPC 服务名。
	Share     config.Share     // OpenIM 地址、密钥、管理员等共享配置。
	Redis     config.Redis     // Redis 连接配置。

	RuntimeEnv string // 运行环境标识，如开发、测试、生产；启动时计算得到。
}

// Start 装配并运行 Chat HTTP API 服务。
//
// index 用于从 ApiConfig.Api.Ports 中选出当前进程监听的端口，支持一个配置启动多个实例。
// 函数会一直阻塞到收到 SIGTERM 或 HTTP 服务异常退出，再返回对应的结果。
func Start(ctx context.Context, index int, cfg *Config) error {
	// 输出并记录运行环境。服务发现创建客户端时会使用该标识。
	cfg.RuntimeEnv = runtimeenv.PrintRuntimeEnvironment()

	// ChatAdmin 至少需要一个用户；后续会取第一个作为 Chat 管理员身份。
	if len(cfg.Share.ChatAdmin) == 0 {
		return errs.New("share chat admin not configured")
	}

	// 按进程下标取得监听端口。下标越界会直接结束启动并返回错误。
	apiPort, err := datautil.GetElemByIndex(cfg.ApiConfig.Api.Ports, index)
	if err != nil {
		return err
	}

	// 建立服务发现客户端。它负责从 Etcd 或其他后端解析内部 RPC 服务地址。
	client, err := kdisc.NewDiscoveryRegister(&cfg.Discovery, cfg.RuntimeEnv, nil)
	if err != nil {
		return err
	}

	// 通过服务名发现并连接 Chat RPC。insecure 表示此 gRPC 连接不使用 TLS；
	// mw.GrpcClient() 会加入项目统一的 gRPC 客户端中间件。
	chatConn, err := client.GetConn(
		ctx,
		cfg.Discovery.RpcService.Chat,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		mw.GrpcClient(),
	)
	if err != nil {
		return err
	}

	// 同样建立到 Admin RPC 的连接，用于 token 解析、管理员数据和客户端配置等功能。
	adminConn, err := client.GetConn(
		ctx,
		cfg.Discovery.RpcService.Admin,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		mw.GrpcClient(),
	)
	if err != nil {
		return err
	}

	// 将连接转换为 protobuf 生成的客户端；同时创建访问 OpenIM Server 的调用器。
	chatClient := chatclient.NewChatClient(chatConn)
	adminClient := adminclient.NewAdminClient(adminConn)
	im := imapi.New(cfg.Share.OpenIM.ApiURL, cfg.Share.OpenIM.Secret, cfg.Share.OpenIM.AdminUserID)

	// util.Api 保存多个 HTTP Handler 共用的上下文信息，例如反向代理头和管理员身份。
	base := util.Api{
		ImUserID:        cfg.Share.OpenIM.AdminUserID,
		ProxyHeader:     cfg.Share.ProxyHeader,
		ChatAdminUserID: cfg.Share.ChatAdmin[0],
	}

	// Api 承载业务 Handler；MW 则用 Admin RPC 执行 token 校验和身份注入。
	adminApi := New(chatClient, adminClient, im, &base)
	mwApi := chatmw.New(adminClient)

	// 使用生产模式关闭 Gin 的调试日志；创建没有默认中间件的 Engine，随后显式注册需要的中间件。
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.Use(
		gin.Recovery(),           // 捕获 panic，避免单个请求导致整个服务崩溃。
		mw.CorsHandler(),         // 添加跨域响应处理。
		mw.GinParseOperationID(), // 解析/生成 operationID，方便日志链路追踪。
	)
	SetChatRoute(engine, adminApi, mwApi)

	// netDone 仅在 HTTP 服务异常停止时通知主协程，netErr 保存对应错误。
	var (
		netDone = make(chan struct{}, 1)
		netErr  error
	)

	// 仅指定端口意味着绑定全部网络接口。HTTP 路由入口由前面构造的 Gin Engine 提供。
	server := http.Server{Addr: fmt.Sprintf(":%d", apiPort), Handler: engine}
	go func() {
		// ListenAndServe 会阻塞，因此放入 goroutine，让主协程继续配置热更新和退出监听。
		err = server.ListenAndServe()
		// Shutdown 造成的 http.ErrServerClosed 属于预期退出，不应被视为启动失败。
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			netErr = errs.WrapMsg(err, fmt.Sprintf("api start err: %s", server.Addr))
			netDone <- struct{}{}
		}
	}()

	// Etcd 模式下监听关键配置文件。配置变更如何生效由 ConfigManager 的 Watch 实现负责。
	if cfg.Discovery.Enable == kdisc.ETCDCONST {
		cm := disetcd.NewConfigManager(client.(*etcd.SvcDiscoveryRegistryImpl).GetClient(),
			[]string{
				config.ChatAPIChatCfgFileName,  // Chat API 自身配置。
				config.DiscoveryConfigFileName, // 服务发现配置。
				config.ShareFileName,           // OpenIM 和管理员等共享配置。
				config.LogConfigFileName,       // 日志配置。
			},
		)
		cm.Watch(ctx)
	}

	// shutdown 使用独立的 Background Context，确保上游 ctx 即使被取消，也仍有 15 秒
	// 用于等待存量 HTTP 请求完成。
	shutdown := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if err := server.Shutdown(ctx); err != nil {
			return errs.WrapMsg(err, "shutdown err")
		}
		return nil
	}

	// 注册给 Etcd 相关的全局关闭流程，供配置/服务注册生命周期统一调用。
	disetcd.RegisterShutDown(shutdown)

	// 等待容器编排系统通常发送的 SIGTERM，或等待 ListenAndServe 报告异常退出。
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	select {
	case <-sigs:
		// 记录终止信号并优雅关闭 HTTP Server。
		program.SIGTERMExit()
		if err := shutdown(); err != nil {
			return err
		}
	case <-netDone:
		// HTTP 服务已非预期地停止，返回后台 goroutine 保存的错误。
		close(netDone)
		return netErr
	}
	return nil
}

// SetChatRoute 将所有 Chat API 的 HTTP 端点绑定到 Handler。
//
// router 使用 gin.IRouter 而非 *gin.Engine，因此该函数既可以注册整个服务的根路由，
// 也可以被嵌入到带前缀的路由组中。
func SetChatRoute(router gin.IRouter, chat *Api, mw *chatmw.MW) {
	// 账户相关：登录、注册和密码流程。注册可匿名进行；若携带管理员 token，
	// CheckAdminOrNil 会将管理员身份写入请求上下文。
	account := router.Group("/account")
	account.POST("/code/send", chat.SendVerifyCode)
	account.POST("/code/verify", chat.VerifyCode)
	account.POST("/register", mw.CheckAdminOrNil, chat.RegisterUser)
	account.POST("/login", chat.Login)
	account.POST("/password/reset", chat.ResetPassword)
	account.POST("/password/change", mw.CheckToken, chat.ChangePassword)

	// 用户资料端点统一套用 CheckToken：校验 token 后，将当前用户信息透传给后续 RPC。
	user := router.Group("/user", mw.CheckToken)
	user.POST("/update", chat.UpdateUserInfo)
	user.POST("/find/public", chat.FindUserPublicInfo)
	user.POST("/find/full", chat.FindUserFullInfo)
	user.POST("/search/full", chat.SearchUserFullInfo)
	user.POST("/search/public", chat.SearchUserPublicInfo)
	user.POST("/rtc/get_token", chat.GetTokenForVideoMeeting)

	// 好友搜索与小程序查询同样需要已登录用户。
	router.POST("/friend/search", mw.CheckToken, chat.SearchFriend)
	router.Group("/applet").POST("/find", mw.CheckToken, chat.FindApplet)

	// 客户端初始化配置和应用版本信息目前不要求 token。
	router.Group("/client_config").POST("/get", chat.GetClientConfig)
	applicationGroup := router.Group("application")
	applicationGroup.POST("/latest_version", chat.LatestApplicationVersion)
	applicationGroup.POST("/page_versions", chat.PageApplicationVersion)

	// OpenIM 会调用该入口进行事件回调；Handler 将请求体转给 Chat RPC 处理。
	router.Group("/callback").POST("/open_im", chat.OpenIMCallback)
}
