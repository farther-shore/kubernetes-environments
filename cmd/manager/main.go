// Command manager runs the environments operator.
package main

import (
	"encoding/json"
	"flag"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/internal/metricsauth"
	"github.com/farther-shore/kubernetes-environments/internal/netguard"
	"github.com/farther-shore/kubernetes-environments/internal/podlogs"
	"github.com/farther-shore/kubernetes-environments/phase"
	"github.com/farther-shore/kubernetes-environments/phase/connection"
	"github.com/farther-shore/kubernetes-environments/phase/database"
	"github.com/farther-shore/kubernetes-environments/phase/gateway"
)

func main() {
	var (
		metricsAddr         = flag.String("metrics-bind-address", "0", `Address the metrics endpoint listens on, such as ":8443". "0" (the default) turns it off.`)
		metricsSecure       = flag.Bool("metrics-secure", true, "Serve metrics over HTTPS and only to callers the cluster says may read them (a token that is allowed to GET /metrics).")
		probeAddr           = flag.String("health-probe-bind-address", ":8081", "Address the health probes listen on.")
		leaderElect         = flag.Bool("leader-elect", false, "Run only one active manager among several replicas.")
		namespace           = flag.String("namespace", os.Getenv("POD_NAMESPACE"), "Namespace the operator runs in. Projects in it get the shortest environment names.")
		defaultPollInterval = flag.Duration("default-poll-interval", 10*time.Second, "How often to poll the Git host for projects that do not set spec.pollInterval.")
		internetEgress      = flag.Bool("allow-internet-egress", true, "Let environment pods open connections to public internet addresses.")

		helperImage            = flag.String("helper-image", os.Getenv("OPERATOR_IMAGE"), "Image holding the operator's helper program at /helper. The operator's own image does.")
		imagePullSecrets       = flag.String("image-pull-secrets", "", "Comma-separated names of Secrets in the operator's namespace: registry logins that the images of the pods the operator itself runs are pulled with.")
		connectorImage         = flag.String("connector-image", connection.DefaultImage, "Farther Shore connector image. Projects cannot change it.")
		connectorReplicas      = flag.Int("connector-replicas", 2, "Replicas of each shared connector of a private network.")
		connectorResources     = flag.String("connector-resources", "", `JSON resources of every connector container, as in a pod: {"requests":{"cpu":"50m","memory":"64Mi"},"limits":{"memory":"256Mi"}}. Empty: a small default.`)
		connectorNamespace     = flag.String("connector-namespace", "environments-connectors", "Namespace the shared connectors of private networks run in.")
		platformAPIURL         = flag.String("platform-api-url", "", "Farther Shore API connectors talk to. Empty: the connector image's default.")
		projectConcurrency     = flag.Int("project-concurrency", 4, "How many projects are polled at once.")
		environmentConcurrency = flag.Int("environment-concurrency", 8, "How many environments are worked on at once.")
		minPollGap             = flag.Duration("min-poll-gap", time.Second, "Shortest time between two polls of one project, however often a poll is asked for.")
		allowInsecureAPIURLs   = flag.Bool("allow-insecure-api-urls", false, "Let Projects and DatabaseBindings name http:// API URLs. Tokens sent to them can be read on the way.")
		allowAPIHosts          = flag.String("allow-api-hosts", "", "Comma-separated host names, addresses or CIDRs inside the cluster or a private network that API URLs may point at, such as a self-hosted Git host: git.internal,10.1.0.0/16. Everything public is always allowed.")
		dnsNamespace           = flag.String("dns-namespace", "kube-system", "Namespace of the cluster's DNS pods; environment pods may send DNS queries only to them.")
		dnsPodLabels           = flag.String("dns-pod-labels", "k8s-app=kube-dns", "Labels of the cluster's DNS pods, as key=value pairs separated by commas.")
		dnsAnyDestination      = flag.Bool("dns-any-destination", false, "Let pods send DNS queries (port 53) to any address. Needed where DNS is answered by a node-local cache; it also lets a pod send anything to port 53 anywhere.")
		dnsPort                = flag.Int("dns-port", 53, "Port the cluster's DNS pods listen on. 5353 on OpenShift.")
		environmentEgress      = flag.String("environment-extra-egress", "", `JSON list of places inside your network that the services of every environment may connect to, besides each other, DNS and public addresses: [{"cidr":"10.1.0.0/16","ports":[5432]},{"namespace":"proxy","ports":[3128]}].`)
		namespaceLabels        = flag.String("namespace-labels", "", `JSON object of labels put on every environment's namespace: {"cost-centre":"previews"}.`)
		namespaceAnnotations   = flag.String("namespace-annotations", "", "JSON object of annotations put on every environment's namespace.")
		trustProjects          = flag.Bool("trust-projects", false, "Let a Project open its environments' network to private places (spec.egress) and label their namespaces (spec.namespace). Only where everyone who may create a Project is trusted with that.")
		podDefaults            = flag.String("pod-defaults", "", `JSON of what every pod the operator itself runs (connectors and their helpers) gets: {"env":[...],"volumes":[...],"volumeMounts":[...],"nodeSelector":{...},"tolerations":[...],"priorityClassName":"...","annotations":{...},"labels":{...}}.`)
		extraEgress            = flag.String("extra-egress", "", `JSON list of extra places the pods the operator itself runs (connectors) may connect to, besides DNS and public addresses: [{"cidr":"10.1.0.0/16","ports":[443]},{"namespace":"git"}].`)
	)
	zapOptions := zap.Options{}
	zapOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))
	log := ctrl.Log.WithName("setup")

	// A setting that cannot be read stops the operator at once: one that
	// was quietly left out would close, or open, more than was meant.
	read := func(name, text string, into any) {
		if text == "" {
			return
		}
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(into); err != nil {
			log.Error(err, "reading --"+name)
			os.Exit(1)
		}
	}
	var peers, environmentPeers []phase.Peer
	read("extra-egress", *extraEgress, &peers)
	read("environment-extra-egress", *environmentEgress, &environmentPeers)
	for name, list := range map[string][]phase.Peer{"extra-egress": peers, "environment-extra-egress": environmentPeers} {
		if err := phase.CheckPeers(list); err != nil {
			log.Error(err, "reading --"+name)
			os.Exit(1)
		}
	}
	var labelsOfNamespaces, annotationsOfNamespaces map[string]string
	read("namespace-labels", *namespaceLabels, &labelsOfNamespaces)
	read("namespace-annotations", *namespaceAnnotations, &annotationsOfNamespaces)
	var defaults phase.PodDefaults
	read("pod-defaults", *podDefaults, &defaults)
	var resources corev1.ResourceRequirements
	if *connectorResources != "" {
		if err := json.Unmarshal([]byte(*connectorResources), &resources); err != nil {
			log.Error(err, "reading --connector-resources")
			os.Exit(1)
		}
	}
	podLabels, err := labels.ConvertSelectorToLabelsMap(*dnsPodLabels)
	if err != nil {
		log.Error(err, "reading --dns-pod-labels")
		os.Exit(1)
	}
	phase.SetDNS(phase.DNSOptions{Namespace: *dnsNamespace, PodLabels: podLabels, AnyDestination: *dnsAnyDestination, Port: int32(*dnsPort)})
	guard := &netguard.Policy{AllowInsecure: *allowInsecureAPIURLs}
	for _, host := range strings.Split(*allowAPIHosts, ",") {
		if host = strings.TrimSpace(host); host != "" {
			guard.AllowedHosts = append(guard.AllowedHosts, host)
		}
	}
	logins := phase.Logins{Namespace: *namespace}
	if *imagePullSecrets != "" {
		logins.Names = strings.Split(*imagePullSecrets, ",")
	}
	metrics := metricsserver.Options{BindAddress: *metricsAddr}
	if *metricsSecure && *metricsAddr != "0" {
		// Metrics name every project and environment of every tenant.
		// They are only given to callers the cluster vouches for.
		metrics.SecureServing = true
		metrics.FilterProvider = metricsauth.Filter
	}
	restConfig := ctrl.GetConfigOrDie()
	logs, err := podlogs.New(restConfig)
	if err != nil {
		log.Error(err, "creating the log reader")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 controller.Scheme(),
		Metrics:                metrics,
		HealthProbeBindAddress: *probeAddr,
		LeaderElection:         *leaderElect,
		LeaderElectionID:       "kubernetes-environments.farthershore.com",
		Cache:                  controller.CacheOptions(),
		Client:                 controller.ClientOptions(),
	})
	if err != nil {
		log.Error(err, "creating the manager")
		os.Exit(1)
	}
	// Extension phases, in the order they run: an environment gets its
	// database first, then its private connection, and is exposed through
	// the gateway last. They are undone in reverse. Add yours here; see
	// docs/phases.md.
	events := mgr.GetEventRecorderFor("kubernetes-environments")
	phase.Register(database.New(database.Options{Guard: guard, Events: events}))
	phase.Register(connection.New(connection.Options{
		Image: *connectorImage, Resources: resources, Replicas: int32(*connectorReplicas),
		HelperImage: *helperImage, Logins: logins, APIURL: *platformAPIURL,
		Namespace: *connectorNamespace, ExtraEgress: peers, Logs: logs,
		Events: events, PodDefaults: defaults,
	}))
	phase.Register(gateway.Phase{})

	ctx := ctrl.SetupSignalHandler()
	err = controller.Setup(ctx, mgr, controller.Config{
		Namespace:           *namespace,
		DefaultPollInterval: *defaultPollInterval,
		AllowInternetEgress: *internetEgress,
		Phases:              phase.Default,
		Guard:               guard,
		ProjectConcurrency:  *projectConcurrency, EnvironmentConcurrency: *environmentConcurrency,
		MinPollGap:        *minPollGap,
		EnvironmentEgress: environmentPeers,
		NamespaceLabels:   labelsOfNamespaces, NamespaceAnnotations: annotationsOfNamespaces,
		TrustProjects: *trustProjects,
	})
	if err != nil {
		log.Error(err, "setting up the controllers")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "adding the health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "adding the readiness check")
		os.Exit(1)
	}

	log.Info("starting", "namespace", *namespace, "defaultPollInterval", defaultPollInterval.String())
	if err := mgr.Start(ctx); err != nil {
		log.Error(err, "running the manager")
		os.Exit(1)
	}
}
