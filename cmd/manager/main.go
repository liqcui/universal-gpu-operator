// Command universal-gpu-operator is the control plane.
//
// It owns no devices and needs no host access. Its jobs: converge components,
// aggregate node state, run the admission webhook, and optionally serve the
// scheduler extender.
package main

import (
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/internal/controller"
	"github.com/liqcui/universal-gpu-operator/internal/scheduler"
	"github.com/liqcui/universal-gpu-operator/internal/version"
	accelwebhook "github.com/liqcui/universal-gpu-operator/internal/webhook"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/all" // register all adapters
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(accelv1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr   = flag.String("metrics-addr", ":8080", "operator metrics address")
		probeAddr     = flag.String("health-probe-addr", ":8081", "health probe address")
		leaderElect   = flag.Bool("leader-elect", true, "leader election")
		defaultNS     = flag.String("namespace", "accelerator-system", "install namespace for components")
		agentImage    = flag.String("agent-image", "harbor.isuanova.com/suanova/accelerator-agent:v0.1.0", "default agent image")
		labelerImage  = flag.String("labeler-image", "harbor.isuanova.com/suanova/accelerator-agent:v0.1.0", "default labeler image")
		validatorImg  = flag.String("validator-image", "busybox:1.36", "default validator image")
		enableWebhook = flag.Bool("enable-webhook", true, "serve the pod admission webhook")
		extenderAddr  = flag.String("extender-addr", "", "optional scheduler extender listen address, e.g. :8888")
		showVersion   = flag.Bool("version", false, "print version and exit")
	)

	klog.InitFlags(nil)
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if flag.NArg() > 0 {
		klog.Errorf("unexpected positional arguments %q (missing quotes around a flag value?)", flag.Args())
		os.Exit(2)
	}

	if *showVersion {
		klog.Infof("%s", version.String())
		os.Exit(0)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")
	log.Info("starting", "version", version.String())

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect,
		LeaderElectionID:       "universal-gpu-operator.accelerator.example.com",
		WebhookServer:          webhook.NewServer(webhook.Options{Port: 9443}),
	})
	if err != nil {
		log.Error(err, "create manager")
		os.Exit(1)
	}

	reconciler := &controller.PolicyReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Recorder:       mgr.GetEventRecorderFor("accelerator-operator"),
		Namespace:      *defaultNS,
		AgentImage:     *agentImage,
		LabelerImage:   *labelerImage,
		ValidatorImage: *validatorImg,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		log.Error(err, "create controller")
		os.Exit(1)
	}

	if *enableWebhook {
		h := accelwebhook.New(mgr.GetClient(), *defaultNS)
		mgr.GetWebhookServer().Register("/mutate-v1-pod", &webhook.Admission{Handler: h})
		log.Info("pod admission webhook registered at /mutate-v1-pod")
	}

	if *extenderAddr != "" {
		ext := scheduler.New(mgr.GetClient(), scheduler.Options{})
		// Weights come from spec.scheduling, read per request from the cached
		// client; the flag only decides whether the server exists.
		ext.ReadPolicy = true
		go func() {
			if err := ext.ListenAndServe(*extenderAddr); err != nil {
				log.Error(err, "extender server stopped")
			}
		}()
		log.Info("scheduler extender listening", "addr", *extenderAddr)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "ready check")
		os.Exit(1)
	}

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "manager exit")
		os.Exit(1)
	}
}
