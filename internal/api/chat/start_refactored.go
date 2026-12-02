// 本文件按职责拆分原 Start 的启动流程，方便分别阅读和修改依赖装配、HTTP 配置与退出逻辑。
// StartRefactored 与原 Start 并存；现有调用方仍使用 Start，只有显式调用新入口才会使用此实现。
// Config 和 SetChatRoute 继续复用 start.go 的定义，因此本文件不是可单独替换 start.go 的完整副本。
package chat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	chatmw "github.com/openimsdk/chat/internal/api/mw"
	"github.com/openimsdk/chat/internal/api/util"
	"github.com/openimsdk/chat/pkg/common/config"
	"github.com/openimsdk/chat/pkg/common/imapi"
	"github.com/openimsdk/chat/pkg/common/kdisc"
	disetcd "github.com/openimsdk/chat/pkg/common/kdisc/etcd"
	adminclient "github.com/openimsdk/chat/pkg/protocol/admin"
	chatclient "github.com/openimsdk/chat/pkg/protocol/chat"
	"github.com/openimsdk/tools/discovery"
	"github.com/openimsdk/tools/discovery/etcd"
	"github.com/openimsdk/tools/errs"
	"github.com/openimsdk/tools/mw"
	"github.com/openimsdk/tools/system/program"
	"github.com/openimsdk/tools/utils/datautil"
	"github.com/openimsdk/tools/utils/runtimeenv"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// chatDependencies 汇总启动阶段创建的依赖，避免通过多个返回值在辅助函数之间传递。
// client 用于后续配置监听；chatAPI 和 middleware 分别承载业务处理和鉴权逻辑。
// 这里只聚合依赖，不新增连接池或改变连接的生命周期管理方式。
type chatDependencies struct {
	client     discovery.SvcDiscoveryRegistry
	chatAPI    *Api
	middleware *chatmw.MW
}

// StartRefactored 按“校验配置 -> 装配依赖 -> 构建并启动服务 -> 监听配置与退出事件”组织流程。
// 拆分的目的在于明确职责：入口展示执行顺序，辅助函数承载各阶段细节；并不改变 HTTP 接口。
// index 从端口列表中选择当前实例的监听端口；函数等待 SIGTERM 或 HTTP 服务异常退出。
// 与原 Start 一样，ctx 传给 RPC 连接和配置监听，取消 ctx 本身不会触发这里的 HTTP 关闭。
func StartRefactored(ctx context.Context, index int, cfg *Config) error {
	cfg.RuntimeEnv = runtimeenv.PrintRuntimeEnvironment()
	if len(cfg.Share.ChatAdmin) == 0 {
		return errs.New("share chat admin not configured")
	}
	port, err := datautil.GetElemByIndex(cfg.ApiConfig.Api.Ports, index)
	if err != nil {
		return err
	}
	deps, err := newChatDependencies(ctx, cfg)
	if err != nil {
		return err
	}
	server := newChatHTTPServer(deps, port)
	// 用一个通道同时传递失败事件和错误，替代原来的 netDone 与 netErr 两份状态。
	// 容量为 1：即使主流程已经走 SIGTERM 分支，后台 goroutine 发送错误时也不会阻塞。
	done := make(chan error, 1)
	go func() {
		// Shutdown 导致的 ErrServerClosed 是预期结果，不作为启动失败上报。
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			done <- errs.WrapMsg(err, fmt.Sprintf("api start err: %s", server.Addr))
		}
	}()
	watchChatConfig(ctx, deps, cfg)
	shutdown := func() error { return shutdownChatServer(server) }
	// 配置修改触发进程重启时也要关闭 HTTP 服务，因此将同一个关闭函数注册到配置管理器。
	disetcd.RegisterShutDown(shutdown)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	// 返回时解除本通道的信号订阅，避免入口退出后仍保留订阅。
	defer signal.Stop(sigs)
	select {
	case <-sigs:
		program.SIGTERMExit()
		return shutdown()
	case err := <-done:
		return err
	}
}

// newChatDependencies 集中处理服务发现、RPC 连接和 API 装配。
// 将这些可能失败的初始化步骤独立出来，使启动入口能够直接检查错误，HTTP 构建函数也无需连接外部服务。
// 调用前须确保 cfg.Share.ChatAdmin 非空；StartRefactored 负责这项校验。
func newChatDependencies(ctx context.Context, cfg *Config) (*chatDependencies, error) {
	client, err := kdisc.NewDiscoveryRegister(&cfg.Discovery, cfg.RuntimeEnv, nil)
	if err != nil {
		return nil, err
	}
	// 保留原来的无 TLS 连接方式及项目统一的 gRPC 客户端中间件。
	chatConn, err := client.GetConn(ctx, cfg.Discovery.RpcService.Chat,
		grpc.WithTransportCredentials(insecure.NewCredentials()), mw.GrpcClient())
	if err != nil {
		return nil, err
	}
	adminConn, err := client.GetConn(ctx, cfg.Discovery.RpcService.Admin,
		grpc.WithTransportCredentials(insecure.NewCredentials()), mw.GrpcClient())
	if err != nil {
		return nil, err
	}

	chatClient := chatclient.NewChatClient(chatConn)
	adminClient := adminclient.NewAdminClient(adminConn)
	im := imapi.New(cfg.Share.OpenIM.ApiURL, cfg.Share.OpenIM.Secret, cfg.Share.OpenIM.AdminUserID)
	base := &util.Api{
		ImUserID:        cfg.Share.OpenIM.AdminUserID,
		ProxyHeader:     cfg.Share.ProxyHeader,
		ChatAdminUserID: cfg.Share.ChatAdmin[0],
	}
	return &chatDependencies{
		client:     client,
		chatAPI:    New(chatClient, adminClient, im, base),
		middleware: chatmw.New(adminClient),
	}, nil
}

// newChatHTTPServer 只装配 HTTP 服务，不监听端口。
// 把服务构建与 ListenAndServe 分开，便于单独检查路由和中间件配置，而不必启动真实监听。
// gin.SetMode 仍会修改 Gin 的全局模式，这一点与原实现一致。
func newChatHTTPServer(deps *chatDependencies, port int) *http.Server {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.Use(gin.Recovery(), mw.CorsHandler(), mw.GinParseOperationID())
	// 路由并未删除：这里调用 start.go 中的 SetChatRoute，沿用全部路径及其鉴权规则。
	SetChatRoute(engine, deps.chatAPI, deps.middleware)
	return &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: engine}
}

// watchChatConfig 隔离 Etcd 特有的配置监听，避免启动入口混入配置文件名和具体客户端类型。
// ConfigManager.Watch 会在后台监听；匹配的配置修改会触发关闭回调并重启进程，而非原地更新 cfg。
func watchChatConfig(ctx context.Context, deps *chatDependencies, cfg *Config) {
	if cfg.Discovery.Enable != kdisc.ETCDCONST {
		return
	}
	// 沿用原实现的假设：启用 Etcd 时，服务发现对象必须是该具体类型，否则断言会 panic。
	registry := deps.client.(*etcd.SvcDiscoveryRegistryImpl)
	cm := disetcd.NewConfigManager(registry.GetClient(), []string{
		config.ChatAPIChatCfgFileName,
		config.DiscoveryConfigFileName,
		config.ShareFileName,
		config.LogConfigFileName,
	})
	cm.Watch(ctx)
}

// shutdownChatServer 统一配置重启与 SIGTERM 两条路径的 HTTP 关闭逻辑。
// 使用独立的 Background Context，让上游 ctx 被取消后，仍有最多 15 秒等待已有请求完成。
// 超时后返回错误；这里沿用原行为，不额外调用 Close 强制终止仍在处理的连接。
func shutdownChatServer(server *http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		return errs.WrapMsg(err, "shutdown err")
	}
	return nil
}
