package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/monsterxx03/linko/pkg/admin"
	"github.com/monsterxx03/linko/pkg/config"
	"github.com/monsterxx03/linko/pkg/dns"
	"github.com/monsterxx03/linko/pkg/mitm"
	"github.com/monsterxx03/linko/pkg/proxy"
	"github.com/monsterxx03/linko/pkg/record"
)

// ServerReadyInfo carries runtime addresses/paths populated once the server
// listeners, MITM manager, and firewall rules are active.
type ServerReadyInfo struct {
	ExplicitProxyURL string
	CACertPath       string
}

// ServerConfig 通用服务器配置
type ServerConfig struct {
	DNSSplitter         *dns.DNSSplitter
	DNSCache            *dns.DNSCache
	RedirectOption      proxy.RedirectOption
	SkipCN              bool          // 是否跳过中国IP分流
	ForceMITM           bool          // 强制启用 MITM（用于 mitm 命令）
	EnableDNS           bool          // 是否启用 DNS 服务器
	EnableExplicitProxy bool          // 是否同时启动显式 HTTP/HTTPS 代理（用于接管子进程代理环境变量）
	RecordPath          string        // 可选：启动时直接录制到的文件路径
	RecordRaw           bool          // 可选：录制时保留敏感请求头原文
	StopAfter           time.Duration // >0 时，就绪后自动运行这么久再退出（capture 用）
	OnReady             func()        // 服务就绪（监听与防火墙规则就位）后调用一次
	// RunTarget, when set, runs after the server and firewall are ready; the
	// server shuts down as soon as RunTarget returns (or a signal arrives).
	RunTarget func(ctx context.Context, ready ServerReadyInfo) error
}

// RunServer 通用服务器启动函数
func RunServer(cfg *config.Config, sc *ServerConfig, logger *slog.Logger) error {
	// 尽早注册信号处理，避免启动期间收到信号时 defer 不执行
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	if err := config.EnsureDirectories(cfg); err != nil {
		return err
	}

	var transparentProxy *proxy.TransparentProxy
	var explicitProxy *proxy.HTTPProxy
	var dnsServer *dns.DNSServer
	var mitmManager *mitm.Manager
	var mitmHandler *proxy.MITMHandler
	var adminServer *admin.AdminServer
	var firewallManager *proxy.FirewallManager

	// 创建 upstream client
	upstreamClient := proxy.NewUpstreamClient(cfg.Upstream)

	// 启动透明代理
	slog.Info("starting transparent proxy", "address", "127.0.0.1:"+cfg.ProxyPort())
	transparentProxy = proxy.NewTransparentProxy("127.0.0.1:"+cfg.ProxyPort(), upstreamClient)
	transparentProxy.SetOnPanic(func(recovered any) {
		slog.Error("proxy goroutine panicked, triggering shutdown", "panic", recovered)
		// 向 sigChan 发送信号触发优雅关闭（非阻塞）
		select {
		case sigChan <- syscall.SIGTERM:
		default:
		}
	})
	if err := transparentProxy.Start(); err != nil {
		return err
	}
	defer transparentProxy.Stop()

	// 启动 DNS 服务器
	if sc.EnableDNS {
		slog.Info("starting DNS server", "address", cfg.DNS.ListenAddr, "force_ipv4", sc.RedirectOption.ForceIPv4)
		dnsServer = dns.NewDNSServer(cfg.DNS.ListenAddr, sc.DNSSplitter, sc.DNSCache)
		dnsServer.SetForceIPv4(sc.RedirectOption.ForceIPv4)
		if err := dnsServer.Start(); err != nil {
			return err
		}
		defer dnsServer.Stop()
	}

	// 初始化 MITM Manager
	if cfg.MITM.Enable || sc.ForceMITM {
		slog.Info("initializing MITM manager",
			"ca_cert", cfg.MITM.CACertPath,
			"cert_cache_dir", cfg.MITM.CertCacheDir,
		)

		var err error
		mitmManager, err = mitm.NewManager(mitm.ManagerConfig{
			CACertPath:          cfg.MITM.CACertPath,
			CAKeyPath:           cfg.MITM.CAKeyPath,
			CertCacheDir:        cfg.MITM.CertCacheDir,
			SiteCertValidity:    cfg.MITM.SiteCertValidity,
			CACertValidity:      cfg.MITM.CACertValidity,
			Enabled:             true,
			MaxBodySize:         cfg.MITM.MaxBodySize,
			EventHistorySize:    cfg.MITM.EventHistorySize,
			LLMEventHistorySize: cfg.MITM.LLMEventHistorySize,
		}, logger)
		if err != nil {
			slog.Error("failed to initialize MITM manager", "error", err)
		} else {
			slog.Info("MITM enabled", "ca_certificate", mitmManager.GetCACertificatePath())

			mitmHandler = proxy.NewMITMHandler(transparentProxy, mitmManager, cfg.MITM.Whitelist, logger)
			transparentProxy.SetMITMHandler(mitmHandler)
			if len(cfg.MITM.Whitelist) > 0 {
				slog.Info("MITM whitelist configured", "domains", cfg.MITM.Whitelist)
			}
		}
	}

	if sc.EnableExplicitProxy {
		explicitProxy = proxy.NewHTTPProxy("127.0.0.1:0", upstreamClient, logger)
		if mitmHandler != nil {
			explicitProxy.SetMITMHandler(mitmHandler)
		}
		if err := explicitProxy.Start(); err != nil {
			return err
		}
		defer explicitProxy.Stop()
	}

	// 启动 Admin 服务器
	var eventBus *mitm.EventBus
	var llmEventBus *mitm.EventBus
	if mitmManager != nil {
		eventBus = mitmManager.GetEventBus()
		llmEventBus = mitmManager.GetLLMEventBus()
		admin.ConfigureEventBusSerializers(eventBus, llmEventBus)
	}

	if cfg.Admin.Enable {
		slog.Info("starting admin server", "address", cfg.Admin.ListenAddr)
		adminServer = admin.NewAdminServer(cfg.Admin.ListenAddr, cfg.Admin.UIPath, cfg.Admin.UIEmbed, dnsServer, eventBus, llmEventBus)
		if err := adminServer.Start(); err != nil {
			return err
		}
		defer adminServer.Stop()
	}

	// 启动命令行指定的单文件录制
	if sc.RecordPath != "" {
		if mitmManager == nil {
			slog.Warn("recording requested but MITM is disabled")
		} else {
			rec := record.NewBusRecorder(eventBus, llmEventBus)
			if err := rec.Start(sc.RecordPath, !sc.RecordRaw); err != nil {
				return err
			}
			slog.Info("recording traffic and LLM events", "output", sc.RecordPath, "masked", !sc.RecordRaw)
			defer func() {
				st, err := rec.Stop()
				if err != nil {
					slog.Warn("failed to close recording file", "output", sc.RecordPath, "error", err)
					return
				}
				slog.Info("recording saved", "output", sc.RecordPath, "events", st.EventCount)
			}()
		}
	}

	// 设置防火墙规则
	if cfg.Firewall.EnableAuto {
		var fwErr error
		firewallManager, fwErr = setupFirewall(cfg, sc)
		if fwErr != nil && sc.RedirectOption.IsScoped() {
			return fmt.Errorf("failed to setup per-process firewall rules: %w", fwErr)
		}
		if firewallManager != nil {
			defer func() {
				deferFunc(firewallManager)
			}()
		}
	}

	ready := ServerReadyInfo{}
	if explicitProxy != nil {
		ready.ExplicitProxyURL = explicitProxy.URL()
	}
	if mitmManager != nil {
		ready.CACertPath = mitmManager.GetCACertificatePath()
	}

	// 等待退出信号（或 capture 的定时窗口 / 目标命令结束）
	if sc.OnReady != nil {
		sc.OnReady()
	}
	if sc.RunTarget != nil {
		targetCtx, cancelTarget := context.WithCancel(context.Background())
		defer cancelTarget()
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-sigChan:
				cancelTarget()
			case <-stopWatch:
			}
		}()
		runErr := sc.RunTarget(targetCtx, ready)
		close(stopWatch)
		// Brief grace window so asynchronous event bus publications from
		// closing connections flush to the recording before shutdown.
		time.Sleep(150 * time.Millisecond)
		slog.Info("target command finished, shutting down server...")
		return runErr
	}
	if sc.StopAfter > 0 {
		select {
		case <-sigChan:
		case <-time.After(sc.StopAfter):
			slog.Info("capture window elapsed, shutting down")
		}
	} else {
		<-sigChan
	}

	slog.Info("shutting down server...")
	return nil
}

func setupFirewall(cfg *config.Config, sc *ServerConfig) (*proxy.FirewallManager, error) {
	slog.Info("setting up firewall rules")

	forceProxyIPs, err := proxy.ResolveHosts(cfg.Firewall.ForceProxyHosts, cfg.DNS.DomesticDNS)
	if err != nil {
		slog.Warn("failed to resolve force proxy hosts", "error", err)
	} else if len(forceProxyIPs) > 0 {
		slog.Info("resolved force proxy hosts to IPs", "ips", forceProxyIPs)
	}

	// Append explicitly configured force-proxy CIDRs (validated IPv4 only).
	// pf tables and nftables interval sets both accept CIDR entries, so these
	// are merged into the same force set used by ForceProxyHosts.
	forceCIDRs := proxy.FilterIPv4CIDRs(cfg.Firewall.ForceProxyCIDRs)
	if len(forceCIDRs) > 0 {
		slog.Info("force proxy CIDRs configured", "cidrs", forceCIDRs)
		forceProxyIPs = append(forceProxyIPs, forceCIDRs...)
	}

	firewallManager := proxy.NewFirewallManager(
		cfg.ProxyPort(),
		cfg.DNSServerPort(),
		cfg.DNS.DomesticDNS,
		sc.RedirectOption,
		forceProxyIPs,
		cfg.Firewall.ReservedDomains,
		cfg.MITM.GID,
		sc.SkipCN,
	)

	if err := firewallManager.SetupFirewallRules(); err != nil {
		slog.Warn("failed to setup firewall rules", "error", err)
		slog.Info("please ensure you have sudo privileges")
		return nil, err
	}
	slog.Info("firewall rules configured successfully")
	return firewallManager, nil
}

func deferFunc(firewallManager *proxy.FirewallManager) {
	if r := recover(); r != nil {
		slog.Error("server panicked", "panic", r)
	}
	slog.Info("cleaning up firewall rules")
	if err := firewallManager.CleanupFirewallRules(); err != nil {
		slog.Warn("failed to remove firewall rules", "error", err)
	} else {
		slog.Info("firewall rules removed successfully")
	}
}
