#![allow(dead_code)]

use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use axum::Router;
use axum::body::Body;
use axum::extract::{Form, Query, State};
use axum::http::{HeaderMap, Method, Request, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use fastcluster_console::app::{self, AppState};
use fastcluster_console::config::Config;
use fastcluster_console::model::Sensitive;
use http_body_util::BodyExt;
use k8s_openapi::api::core::v1::{Event, ObjectReference};
use k8s_openapi::api::rbac::v1::{ClusterRole, ClusterRoleBinding, Role, RoleBinding};
use k8s_openapi::apiextensions_apiserver::pkg::apis::apiextensions::v1::CustomResourceDefinition;
use kube::api::{Api, PostParams};
use kube::config::{KubeConfigOptions, Kubeconfig};
use ring::rand::SystemRandom;
use ring::signature::{ECDSA_P256_SHA256_FIXED_SIGNING, EcdsaKeyPair, KeyPair};
use serde_json::{Value, json};
use tokio_util::sync::CancellationToken;
use tower::ServiceExt;

pub const HOST: &str = "console.example.com";
pub const ORIGIN: &str = "https://console.example.com";
pub const AUDIENCE: &str = "fastcluster-api";
pub const CLIENT_SECRET: &str = "oidc-client-secret-value-0001";
pub const FIRST_PASSWORD: &str = "first-password-value-0001";
pub const STATIC_ADMIN: &str = "static-admin-token-value-0001";
pub const STATIC_DEV: &str = "static-developer-token-value-0001";

const ACCESS: &str = r#"
roles:
  - name: operator
    permissions: ["clusters:admin", "tokens:admin", "clusters:read", "clusters:connect", "tokens:read", "tokens:write"]
  - name: team-connect
    permissions: ["clusters:read", "clusters:connect"]
bindings:
  - subject: group:operators
    role: operator
    global: true
  - subject: group:pay-connect
    role: team-connect
    scopes: [PAY]
  - subject: group:dev
    role: developer
    global: true
  - subject: group:view
    role: viewer
    global: true
  - subject: group:ops
    role: admin
    global: true
  - subject: group:audit
    role: auditor
    global: true
  - subject: group:pay
    role: developer
    scopes: [PAY]
  - subject: group:pay-view
    role: viewer
    scopes: [PAY]
  - subject: group:pay-lead
    role: team-lead
    scopes: [PAY]
  - subject: group:ship
    role: developer
    scopes: [SHIP]
  - subject: group:ship-lead
    role: team-lead
    scopes: [SHIP]
  - subject: group:every-lead
    role: team-lead
    scopes: ["*"]
  - subject: group:fastcluster-local-administrators
    role: admin
    global: true
"#;

#[macro_export]
macro_rules! env_or_skip {
    () => {
        match $crate::common::Env::get().await {
            Some(e) => e,
            None => {
                eprintln!("skipped: run hack/test.sh");
                return;
            }
        }
    };
}

#[derive(Clone)]
struct Capture(Arc<Mutex<Vec<u8>>>);

impl std::io::Write for Capture {
    fn write(&mut self, b: &[u8]) -> std::io::Result<usize> {
        self.0.lock().unwrap().extend_from_slice(b);
        Ok(b.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

static LOGS: OnceLock<Capture> = OnceLock::new();

pub fn logs() -> String {
    String::from_utf8_lossy(&LOGS.get().unwrap().0.lock().unwrap()).into_owned()
}

fn capture_logs() {
    LOGS.get_or_init(|| {
        let buf = Capture(Arc::new(Mutex::new(Vec::new())));
        let writer = buf.clone();
        tracing_subscriber::fmt()
            .with_env_filter(tracing_subscriber::EnvFilter::new(
                fastcluster_console::cli::log_filter("trace"),
            ))
            .with_ansi(false)
            .with_writer(move || writer.clone())
            .init();
        buf
    });
}

pub struct Env {
    pub database_url: String,
    pub admin_kubeconfig: String,
    pub console_kubeconfig: String,
}

pub fn unique(prefix: &str) -> String {
    static N: AtomicU32 = AtomicU32::new(0);
    format!(
        "{prefix}-{}-{}",
        std::process::id(),
        N.fetch_add(1, Ordering::SeqCst)
    )
}

pub async fn client(path: &str) -> kube::Client {
    let file = Kubeconfig::read_from(path).unwrap();
    let config = kube::Config::from_custom_kubeconfig(file, &KubeConfigOptions::default())
        .await
        .unwrap();
    kube::Client::try_from(config).unwrap()
}

/// What the way to the Kubernetes API does wrong.
#[derive(Clone, Default)]
pub struct Faults {
    /// A create reaches the API server, but its answer is lost.
    pub lose_create: Arc<AtomicBool>,
    /// A watch gets no answer, and no error either.
    pub hang_watch: Arc<AtomicBool>,
}

async fn faulty_client(path: &str, faults: Faults) -> kube::Client {
    let real = client(path).await;
    let service = tower::service_fn(move |req: Request<kube::client::Body>| {
        let (real, faults) = (real.clone(), faults.clone());
        async move {
            let watch = req.uri().query().is_some_and(|q| q.contains("watch=true"));
            while watch && faults.hang_watch.load(Ordering::SeqCst) {
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
            let create = req.method() == Method::POST;
            let answer = real.send(req).await;
            if create && faults.lose_create.load(Ordering::SeqCst) {
                return Err(kube::Error::Service("the connection was lost".into()));
            }
            answer
        }
    });
    kube::Client::new(service, "default")
}

fn from<T: serde::de::DeserializeOwned>(v: Value) -> T {
    serde_json::from_value(v).unwrap()
}

async fn ensure<K>(api: Api<K>, object: Value)
where
    K: kube::Resource + Clone + std::fmt::Debug + serde::de::DeserializeOwned + serde::Serialize,
{
    match api.create(&PostParams::default(), &from(object)).await {
        Ok(_) => {}
        Err(kube::Error::Api(e)) if e.code == 409 => {}
        Err(e) => panic!("{e}"),
    }
}

static SETUP: tokio::sync::OnceCell<()> = tokio::sync::OnceCell::const_new();

async fn install(admin: kube::Client) {
    let crd: CustomResourceDefinition = serde_yaml_ng::from_str(
        &std::fs::read_to_string(concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../charts/fastcluster/templates/fastcluster.franshub.io_virtualclusters.yaml"
        ))
        .unwrap(),
    )
    .unwrap();
    ensure::<CustomResourceDefinition>(Api::all(admin.clone()), serde_json::to_value(crd).unwrap())
        .await;
    ensure::<ClusterRole>(
        Api::all(admin.clone()),
        json!({"metadata": {"name": "console"}, "rules": [{
            "apiGroups": ["fastcluster.franshub.io"],
            "resources": ["virtualclusters"],
            "verbs": ["get", "list", "watch", "create", "patch", "delete"],
        }, {"apiGroups": [""], "resources": ["nodes"], "verbs": ["list"]}]}),
    )
    .await;
    let subject =
        json!([{"apiGroup": "rbac.authorization.k8s.io", "kind": "User", "name": "console"}]);
    ensure::<ClusterRoleBinding>(
        Api::all(admin.clone()),
        json!({"metadata": {"name": "console"}, "subjects": subject,
            "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "console"}}),
    )
    .await;
    ensure::<Role>(
        Api::namespaced(admin.clone(), "default"),
        json!({"metadata": {"name": "console"}, "rules": [
            {"apiGroups": [""], "resources": ["events"], "verbs": ["list"]},
            {"apiGroups": ["coordination.k8s.io"], "resources": ["leases"], "verbs": ["get", "update"]}]}),
    )
    .await;
    ensure::<RoleBinding>(
        Api::namespaced(admin.clone(), "default"),
        json!({"metadata": {"name": "console"}, "subjects": subject,
            "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "console"}}),
    )
    .await;
    let api: Api<fastcluster_console::crd::VirtualCluster> = Api::all(admin);
    for _ in 0..200 {
        if api.list(&Default::default()).await.is_ok() {
            return;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    panic!("the CRD did not become available");
}

impl Env {
    pub async fn get() -> Option<Env> {
        let var = |k: &str| std::env::var(k).ok();
        let env = Env {
            database_url: var("FASTCLUSTER_TEST_DATABASE_URL")?,
            admin_kubeconfig: var("FASTCLUSTER_TEST_ADMIN_KUBECONFIG")?,
            console_kubeconfig: var("FASTCLUSTER_TEST_CONSOLE_KUBECONFIG")?,
        };
        capture_logs();
        SETUP
            .get_or_init(|| async { install(client(&env.admin_kubeconfig).await).await })
            .await;
        Some(env)
    }

    pub async fn database(&self) -> String {
        let name = unique("console_test").replace('-', "_");
        let pool = sqlx::PgPool::connect(&self.database_url).await.unwrap();
        sqlx::query(sqlx::AssertSqlSafe(format!("create database {name}")))
            .execute(&pool)
            .await
            .unwrap();
        let (base, _) = self.database_url.rsplit_once('/').unwrap();
        format!("{base}/{name}?sslmode=disable")
    }

    pub async fn app(&self) -> App {
        self.app_with(|_| {}, Faults::default()).await
    }

    pub async fn app_with(&self, edit: impl FnOnce(&mut Config), faults: Faults) -> App {
        let database = self.database().await;
        let idp = Idp::start().await;
        self.start(&database, &idp, true, edit, faults).await
    }

    /// A console with local accounts and the first administrator `admin`, with the identity provider or without it.
    pub async fn local(&self, database: &str, idp: &Idp, oidc: bool) -> App {
        self.local_with(database, idp, oidc, |_| {}).await
    }

    pub async fn local_with(
        &self,
        database: &str,
        idp: &Idp,
        oidc: bool,
        more: impl FnOnce(&mut Config),
    ) -> App {
        let file = std::env::temp_dir().join(unique("first-password"));
        std::fs::write(&file, format!("{FIRST_PASSWORD}\n")).unwrap();
        let sign_in =
            json!({"local": {"firstAdministrator": {"name": "admin", "passwordFile": file}}});
        let edit = |c: &mut Config| {
            c.sign_in = from(sign_in);
            more(c);
        };
        let app = self.start(database, idp, oidc, edit, Faults::default());
        let app = app.await;
        std::fs::remove_file(&file).unwrap();
        app
    }

    pub async fn replica(&self, database: &str, idp: &Idp) -> App {
        self.replica_with(database, idp, |_| {}).await
    }

    pub async fn replica_with(
        &self,
        database: &str,
        idp: &Idp,
        edit: impl FnOnce(&mut Config),
    ) -> App {
        self.start(database, idp, true, edit, Faults::default())
            .await
    }

    async fn start(
        &self,
        database: &str,
        idp: &Idp,
        with_oidc: bool,
        edit: impl FnOnce(&mut Config),
        faults: Faults,
    ) -> App {
        let name = database.rsplit_once('/').unwrap().1;
        let suffix = name.trim_end_matches("?sslmode=disable").replace('_', "-");
        let (pay, ship) = (format!("pay-{suffix}"), format!("ship-{suffix}"));
        let access = ACCESS.replace("PAY", &pay).replace("SHIP", &ship);
        let dir = std::env::temp_dir().join(unique("console-cfg"));
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("access.yaml"), access).unwrap();
        std::fs::write(
            dir.join("tokens"),
            format!("ops-bot:admin:{STATIC_ADMIN}\nci-bot:developer:{STATIC_DEV}\n"),
        )
        .unwrap();
        let yaml = format!(
            r#"
server:
  publicUrl: {ORIGIN}
  authFailuresPerMinute: 30
access:
  file: {dir}/access.yaml
  staticTokensFile: {dir}/tokens
applications:
  domain: apps.example.com
profiles:
  - name: small
    budget: {{cpu: "1", memory: 1Gi, storage: 1Gi, pods: 10}}
    maxAge: 7d
    idleTimeout: 1d
    storageClasses: [{{name: fast, default: true}}, {{name: bulk}}]
    egress:
      internet: false
      allow:
        - cidr: 198.51.100.0/24
          ports: [{{protocol: TCP, port: 5432}}, {{protocol: UDP, port: 8000, endPort: 8099}}]
        - cidr: 2001:db8::/32
    routing: {{gateway: Shared}}
  - name: huge
    budget: {{cpu: "100", memory: 1Gi, storage: 1Gi, pods: 10}}
    maxAge: 7d
    storageClasses: [{{name: fast}}]
    egress: {{internet: true}}
  - name: bare
    budget: {{cpu: "1", memory: 1Gi, storage: "0", pods: 10}}
    maxAge: 7d
    volumes: Delete
    egress: {{internet: true}}
limits:
  clustersPerOwner: 3
  totalPerOwner: {{cpu: "4", memory: 8Gi, storage: 10Gi}}
  clustersPerTeam: 4
  totalPerTeam: {{cpu: "10", memory: 10Gi, storage: 10Gi}}
  teams:
    {ship}: {{clusters: 9, cpu: "2", memory: 10Gi, storage: 10Gi}}
"#,
            dir = dir.display()
        );
        let key = std::env::temp_dir().join(format!("{suffix}.pem"));
        if !key.exists() {
            new_key(&key);
        }
        let mut cfg: Config = serde_yaml_ng::from_str(&yaml).unwrap();
        cfg.credentials.key_file = Some(key.clone());
        edit(&mut cfg);
        cfg.validate().unwrap();
        let oidc: HashMap<&str, String> = HashMap::from([
            ("FASTCLUSTER_CONSOLE_OIDC_ISSUER", idp.issuer()),
            ("FASTCLUSTER_CONSOLE_OIDC_CLIENT_ID", "console".into()),
            (
                "FASTCLUSTER_CONSOLE_OIDC_CLIENT_SECRET",
                CLIENT_SECRET.into(),
            ),
            ("FASTCLUSTER_CONSOLE_OIDC_API_AUDIENCE", AUDIENCE.into()),
        ]);
        let inputs = app::inputs(&cfg, &|k| oidc.get(k).filter(|_| with_oidc).cloned()).unwrap();
        let state = app::build(
            cfg,
            inputs,
            faulty_client(&self.console_kubeconfig, faults).await,
            &Sensitive::new(database.to_string()),
            CancellationToken::new(),
        )
        .await
        .unwrap();
        std::fs::remove_dir_all(&dir).unwrap();
        for _ in 0..200 {
            if state.clusters.ready() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
        assert!(state.clusters.ready());
        App {
            router: app::router(state.clone()),
            state,
            idp: idp.clone(),
            admin: client(&self.admin_kubeconfig).await,
            database: database.to_string(),
            pay,
            ship,
            key,
        }
    }
}

/// What the operator does when there is no key.
pub fn new_key(path: &Path) {
    let pair = rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).unwrap();
    std::fs::write(path, pair.serialize_pem()).unwrap();
}

#[derive(Clone)]
pub struct App {
    pub router: Router,
    pub state: AppState,
    pub idp: Idp,
    pub admin: kube::Client,
    pub database: String,
    pub pay: String,
    pub ship: String,
    /// The file with the signing key.
    pub key: PathBuf,
}

pub struct Resp {
    pub status: u16,
    pub headers: HeaderMap,
    pub body: Value,
    pub text: String,
}

impl Resp {
    /// The session cookie that the answer sets, as a browser sends it back.
    pub fn session(&self) -> String {
        let cookies = self.headers.get_all(header::SET_COOKIE).iter();
        cookies
            .filter_map(|v| v.to_str().ok()?.split(';').next())
            .find(|c| c.contains("fastcluster_session=") && !c.ends_with('='))
            .expect("a session cookie")
            .to_string()
    }

    pub fn code(&self) -> &str {
        self.body["code"].as_str().unwrap_or_default()
    }
}

impl App {
    pub async fn request(
        &self,
        method: Method,
        path: &str,
        headers: &[(&str, &str)],
        body: Option<Value>,
    ) -> Resp {
        let mut rb = Request::builder().method(method).uri(path);
        if !headers.iter().any(|(k, _)| *k == "host") {
            rb = rb.header(header::HOST, HOST);
        }
        for (k, v) in headers {
            rb = rb.header(*k, *v);
        }
        let req = match body {
            Some(b) => rb
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(b.to_string())),
            None => rb.body(Body::empty()),
        }
        .unwrap();
        let r = self.router.clone().oneshot(req).await.unwrap();
        let status = r.status().as_u16();
        let headers = r.headers().clone();
        let bytes = r.into_body().collect().await.unwrap().to_bytes();
        let text = String::from_utf8_lossy(&bytes).into_owned();
        Resp {
            status,
            headers,
            body: serde_json::from_str(&text).unwrap_or(Value::Null),
            text,
        }
    }

    pub async fn call(&self, method: Method, path: &str, token: &str, body: Option<Value>) -> Resp {
        let auth = format!("Bearer {token}");
        self.request(method, path, &[("authorization", &auth)], body)
            .await
    }

    pub async fn get(&self, path: &str, token: &str) -> Resp {
        self.call(Method::GET, path, token, None).await
    }

    pub async fn post(&self, path: &str, token: &str, body: Value) -> Resp {
        self.call(Method::POST, path, token, Some(body)).await
    }

    pub async fn create(&self, token: &str, name: &str) -> Resp {
        self.post(
            "/api/v1/clusters",
            token,
            json!({"name": name, "profile": "small"}),
        )
        .await
    }

    pub async fn create_in(&self, token: &str, name: &str, team: &str) -> Resp {
        self.post(
            "/api/v1/clusters",
            token,
            json!({"name": name, "profile": "small", "team": team}),
        )
        .await
    }

    /// Waits until the watch cache has the clusters, because reports are read from it.
    pub async fn cached(&self, names: &[&str]) {
        for _ in 0..200 {
            if names
                .iter()
                .all(|n| self.state.clusters.cached_get(n).is_some())
            {
                return;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        panic!("{names:?} did not reach the cache");
    }

    /// Waits until the watch cache has this version of a cluster.
    pub async fn has_version(&self, name: &str, version: Option<&str>) {
        for _ in 0..200 {
            let cached = self.state.clusters.cached_get(name);
            if cached.is_some_and(|c| c.metadata.resource_version.as_deref() == version) {
                return;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        panic!("{version:?} of {name} did not reach the cache");
    }

    /// Creates a cluster the way kubectl does, past the console.
    pub async fn kubectl_create(&self, name: &str, owner: &str, team: &str) {
        self.kubectl_create_for(name, ("User", owner), team).await;
    }

    pub async fn kubectl_create_for(&self, name: &str, owner: (&str, &str), team: &str) {
        let api: Api<fastcluster_console::crd::VirtualCluster> = Api::all(self.admin.clone());
        let vc = from(json!({
            "apiVersion": "fastcluster.franshub.io/v1beta1",
            "kind": "VirtualCluster",
            "metadata": {"name": name},
            "spec": {"owner": {"kind": owner.0, "name": owner.1}, "team": team,
                "budget": {"cpu": "1", "memory": "1Gi", "storage": "1Gi", "pods": 5}},
        }));
        api.create(&PostParams::default(), &vc).await.unwrap();
        self.cached(&[name]).await;
    }

    pub async fn status(&self, name: &str, used: Value) {
        let api: Api<fastcluster_console::crd::VirtualCluster> = Api::all(self.admin.clone());
        let patch = json!({"status": {"phase": "Ready", "used": &used}});
        api.patch_status(name, &Default::default(), &kube::api::Patch::Merge(patch))
            .await
            .unwrap();
        for _ in 0..200 {
            let seen = self
                .state
                .clusters
                .cached_get(name)
                .and_then(|v| serde_json::to_value(v.status.as_ref()?.used.as_ref()?).ok());
            if seen.as_ref() == Some(&used) {
                return;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        panic!("the status of {name} did not reach the cache");
    }

    pub async fn kubeconfig(&self, token: &str, name: &str) -> Resp {
        self.get(&format!("/api/v1/clusters/{name}/kubeconfig"), token)
            .await
    }

    pub async fn credential(&self, token: &str, name: &str) -> Resp {
        let path = format!("/api/v1/clusters/{name}/credential");
        self.call(Method::POST, &path, token, None).await
    }

    /// Signs in with a local account.
    pub async fn local_sign_in(&self, name: &str, password: &str, new: Option<&str>) -> Resp {
        let body = json!({"name": name, "password": password, "newPassword": new});
        let headers = [("x-franshub-request", "1")];
        self.request(Method::POST, "/api/v1/sign-in", &headers, Some(body))
            .await
    }

    /// The same request with a browser session and a body.
    pub async fn browser(&self, method: Method, path: &str, cookie: &str, body: Value) -> Resp {
        let headers = [("cookie", cookie), ("x-franshub-request", "1")];
        self.request(method, path, &headers, Some(body)).await
    }

    /// The same request with a browser session.
    pub async fn with_cookie(&self, method: Method, path: &str, cookie: &str) -> Resp {
        let headers = [("cookie", cookie), ("x-franshub-request", "1")];
        self.request(method, path, &headers, None).await
    }

    /// Moves every confirmation into the past.
    pub async fn age_all(&self) {
        self.sql("update console_people set confirmed_at = now() - interval '3 hours'")
            .await;
    }

    pub async fn gone(&self, name: &str) {
        for _ in 0..200 {
            if self.state.clusters.cached_get(name).is_none() {
                return;
            }
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
        panic!("{name} is still there");
    }

    /// Moves the last confirmation of a person into the past.
    pub async fn age(&self, name: &str, minutes: i32) {
        let pool = sqlx::PgPool::connect(&self.database).await.unwrap();
        let done = sqlx::query("update console_people set confirmed_at = now() - make_interval(mins => $2), tried_at = null where name = $1")
            .bind(name)
            .bind(minutes)
            .execute(&pool)
            .await
            .unwrap();
        assert_eq!(done.rows_affected(), 1, "{name}");
    }

    pub async fn api_token(&self, owner: &str, permissions: &[&str]) -> (String, String) {
        let r = self
            .post(
                "/api/v1/tokens",
                owner,
                json!({"name": "agent", "permissions": permissions}),
            )
            .await;
        assert_eq!(r.status, 201, "{}", r.text);
        (
            r.body["token"].as_str().unwrap().into(),
            r.body["info"]["id"].as_str().unwrap().into(),
        )
    }

    pub async fn give(&self, token: &str, name: &str, owner: Value) -> Resp {
        let path = format!("/api/v1/clusters/{name}/owner");
        self.call(Method::PUT, &path, token, Some(owner)).await
    }

    pub async fn robot(&self, lead: &str, team: &str, name: &str) {
        let body = json!({"team": team, "name": name});
        let r = self.post("/api/v1/robots", lead, body).await;
        assert_eq!(r.status, 201, "{}", r.text);
    }

    pub async fn robot_token(&self, lead: &str, team: &str, name: &str, can: &[&str]) -> String {
        let path = format!("/api/v1/robots/{team}/{name}/tokens");
        let body = json!({"name": "pipeline", "permissions": can});
        let r = self.post(&path, lead, body).await;
        assert_eq!(r.status, 201, "{}", r.text);
        r.body["token"].as_str().unwrap().into()
    }

    /// The owner in the Kubernetes API, as kind and name.
    pub async fn owner(&self, name: &str) -> (String, String) {
        let api: Api<fastcluster_console::crd::VirtualCluster> = Api::all(self.admin.clone());
        let owner = api.get(name).await.unwrap().spec.owner;
        (format!("{:?}", owner.kind), owner.name)
    }

    pub async fn mcp(&self, token: &str, tool: &str, args: Value) -> Resp {
        let auth = format!("Bearer {token}");
        self.request(
            Method::POST,
            "/mcp",
            &[
                ("authorization", &auth),
                ("accept", "application/json, text/event-stream"),
            ],
            Some(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                "params": {"name": tool, "arguments": args}})),
        )
        .await
    }

    /// Makes every write of an audit record fail.
    pub async fn break_audit(&self) {
        self.sql("alter table platform_audit rename to hidden_audit")
            .await;
    }

    pub async fn sql(&self, statement: &'static str) {
        let pool = sqlx::PgPool::connect(&self.database).await.unwrap();
        sqlx::query(statement).execute(&pool).await.unwrap();
    }

    pub async fn delete(&self, token: &str, name: &str) -> Resp {
        let path = format!("/api/v1/clusters/{name}");
        self.call(Method::DELETE, &path, token, None).await
    }

    pub async fn audit_text(&self) -> String {
        // The record of a failed sign-in comes after its answer.
        tokio::time::sleep(Duration::from_millis(200)).await;
        let pool = sqlx::PgPool::connect(&self.database).await.unwrap();
        let rows: Vec<String> =
            sqlx::query_scalar("select row_to_json(a)::text from platform_audit a order by id")
                .fetch_all(&pool)
                .await
                .unwrap();
        rows.join("\n")
    }

    pub async fn audit_events(&self, action: &str) -> Vec<Value> {
        self.audit_text()
            .await
            .lines()
            .map(|l| serde_json::from_str::<Value>(l).unwrap())
            .filter(|e| e["action"] == action)
            .collect()
    }

    /// Writes what the operator writes for a kubeconfig. Returns the UID and the certificate authority.
    pub async fn operator(&self, name: &str) -> (String, String) {
        let ca = rcgen::generate_simple_self_signed(vec!["ca.example.com".into()]).unwrap();
        let ca = STANDARD.encode(ca.cert.pem());
        self.endpoint(name, "https://203.0.113.10:30443", &ca).await;
        let api: Api<fastcluster_console::crd::VirtualCluster> = Api::all(self.admin.clone());
        let uid = api.get(name).await.unwrap().metadata.uid.unwrap();
        (uid, ca)
    }

    pub async fn endpoint(&self, name: &str, endpoint: &str, ca: &str) {
        let api: Api<fastcluster_console::crd::VirtualCluster> = Api::all(self.admin.clone());
        let patch = json!({"status": {"endpoint": endpoint, "certificateAuthority": ca}});
        api.patch_status(name, &Default::default(), &kube::api::Patch::Merge(patch))
            .await
            .unwrap();
    }

    pub async fn event(&self, uid: &str, name: &str, message: &str) {
        let api: Api<Event> = Api::namespaced(self.admin.clone(), "default");
        let event = Event {
            metadata: from(json!({"name": unique("event")})),
            involved_object: ObjectReference {
                kind: Some("VirtualCluster".into()),
                name: Some(name.into()),
                uid: Some(uid.into()),
                ..Default::default()
            },
            reason: Some("Testing".into()),
            message: Some(message.into()),
            type_: Some("Normal".into()),
            last_timestamp: Some(from(json!("2026-12-30T10:00:00Z"))),
            ..Default::default()
        };
        api.create(&PostParams::default(), &event).await.unwrap();
    }
}

/// What the identity provider knows and how it behaves.
#[derive(Default)]
pub struct Directory {
    codes: BTreeMap<String, (String, String)>,
    /// Name and groups by `sub`.
    pub people: BTreeMap<String, (String, Vec<String>)>,
    /// `sub` by refresh token. Each works once.
    pub refresh: BTreeMap<String, String>,
    /// Gives no refresh tokens.
    pub plain: bool,
    /// Answers this instead of tokens.
    pub fails: Option<(u16, &'static str)>,
    pub delay: Duration,
    /// Serves no discovery document, or, when it hangs, gives no answer at all.
    pub away: bool,
    pub hangs: bool,
    /// Puts another `sub` into the next ID tokens.
    pub mix_up: Option<String>,
    pub refreshes: usize,
}

#[derive(Clone)]
pub struct Idp {
    url: String,
    key: Arc<EcdsaKeyPair>,
    pub directory: Arc<Mutex<Directory>>,
}

fn b64(v: &Value) -> String {
    URL_SAFE_NO_PAD.encode(serde_json::to_vec(v).unwrap())
}

fn now() -> i64 {
    chrono::Utc::now().timestamp()
}

impl Idp {
    pub async fn start() -> Idp {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        let rng = SystemRandom::new();
        let pkcs8 = EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &rng).unwrap();
        let key = EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, pkcs8.as_ref(), &rng)
            .unwrap();
        let idp = Idp {
            url,
            key: Arc::new(key),
            directory: Arc::default(),
        };
        let app = Router::new()
            .route("/.well-known/openid-configuration", get(discovery))
            .route("/token", post(token))
            .route("/jwks", get(jwks))
            .with_state(idp.clone());
        std::thread::spawn(move || {
            let listener = listener.into_std().unwrap();
            tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .unwrap()
                .block_on(async move {
                    let listener = tokio::net::TcpListener::from_std(listener).unwrap();
                    axum::serve(listener, app).await.unwrap()
                });
        });
        idp
    }

    pub fn issuer(&self) -> String {
        self.url.clone()
    }

    fn sign(&self, claims: &Value) -> String {
        let input = format!(
            "{}.{}",
            b64(&json!({"alg": "ES256", "typ": "JWT", "kid": "k1"})),
            b64(claims)
        );
        let sig = self
            .key
            .sign(&SystemRandom::new(), input.as_bytes())
            .unwrap();
        format!("{input}.{}", URL_SAFE_NO_PAD.encode(sig.as_ref()))
    }

    pub fn jwt(&self, name: &str, groups: &[&str]) -> String {
        self.jwt_with(name, json!({"groups": groups}))
    }

    /// A bearer token with other claims; `null` leaves one out.
    pub fn jwt_with(&self, name: &str, change: Value) -> String {
        let mut claims = json!({
            "iss": self.url, "aud": AUDIENCE, "sub": format!("sub-{name}"),
            "preferred_username": name, "iat": now(), "exp": now() + 600,
        });
        for (k, v) in change.as_object().unwrap() {
            claims[k] = v.clone();
        }
        claims.as_object_mut().unwrap().retain(|_, v| !v.is_null());
        self.sign(&claims)
    }

    pub fn change(&self, edit: impl FnOnce(&mut Directory)) {
        edit(&mut self.directory.lock().unwrap());
    }

    pub fn groups(&self, name: &str, groups: &[&str]) {
        let groups = groups.iter().map(|g| g.to_string()).collect();
        let sub = format!("sub-{name}");
        self.change(|d| d.people.get_mut(&sub).unwrap().1 = groups);
    }

    pub fn refreshes(&self) -> usize {
        self.directory.lock().unwrap().refreshes
    }

    pub async fn sign_in(&self, app: &App, name: &str, groups: &[&str]) -> String {
        let r = self
            .callback(app, &format!("sub-{name}"), name, groups)
            .await;
        r.session()
    }

    /// The answer to the browser that comes back from the provider.
    pub async fn callback(&self, app: &App, sub: &str, name: &str, groups: &[&str]) -> Resp {
        let r = app.request(Method::GET, "/auth/login", &[], None).await;
        assert_eq!(r.status, 302, "{}", r.text);
        let location = url::Url::parse(r.headers[header::LOCATION].to_str().unwrap()).unwrap();
        let q: HashMap<_, _> = location.query_pairs().into_owned().collect();
        let code = unique("code");
        let groups = groups.iter().map(|g| g.to_string()).collect();
        self.change(|d| {
            d.codes
                .insert(code.clone(), (q["nonce"].clone(), sub.into()));
            d.people.insert(sub.into(), (name.into(), groups));
        });
        let login = r.headers[header::SET_COOKIE].to_str().unwrap();
        let login = login.split(';').next().unwrap().to_string();
        let path = format!("/auth/callback?code={code}&state={}", q["state"]);
        let r = app
            .request(Method::GET, &path, &[("cookie", &login)], None)
            .await;
        assert_eq!(r.status, 302, "{}", r.text);
        r
    }
}

async fn discovery(State(idp): State<Idp>) -> Response {
    let (away, hangs) = {
        let d = idp.directory.lock().unwrap();
        (d.away, d.hangs)
    };
    if hangs {
        std::future::pending::<()>().await;
    }
    if away {
        return StatusCode::BAD_GATEWAY.into_response();
    }
    axum::Json(json!({
        "issuer": idp.url,
        "authorization_endpoint": format!("{}/authorize", idp.url),
        "token_endpoint": format!("{}/token", idp.url),
        "jwks_uri": format!("{}/jwks", idp.url),
        "response_types_supported": ["code"],
        "id_token_signing_alg_values_supported": ["ES256"],
        "code_challenge_methods_supported": ["S256"],
    }))
    .into_response()
}

async fn jwks(State(idp): State<Idp>) -> impl IntoResponse {
    let p = idp.key.public_key().as_ref();
    axum::Json(
        json!({"keys": [{"kty": "EC", "crv": "P-256", "kid": "k1", "use": "sig", "alg": "ES256",
        "x": URL_SAFE_NO_PAD.encode(&p[1..33]), "y": URL_SAFE_NO_PAD.encode(&p[33..65])}]}),
    )
}

async fn token(
    State(idp): State<Idp>,
    Query(_): Query<HashMap<String, String>>,
    Form(f): Form<HashMap<String, String>>,
) -> (StatusCode, axum::Json<Value>) {
    let refresh = f.get("refresh_token");
    let delay = {
        let mut d = idp.directory.lock().unwrap();
        d.refreshes += usize::from(refresh.is_some());
        d.delay
    };
    tokio::time::sleep(delay).await;
    let mut d = idp.directory.lock().unwrap();
    if let Some((status, error)) = d.fails {
        let status = StatusCode::from_u16(status).unwrap();
        return (status, axum::Json(json!({"error": error})));
    }
    let entry = match refresh {
        Some(token) => d.refresh.remove(token).map(|sub| (None, sub)),
        None => f
            .get("code")
            .and_then(|c| d.codes.remove(c))
            .map(|(nonce, sub)| (Some(nonce), sub)),
    };
    let entry = entry.and_then(|(nonce, sub)| Some((nonce, d.people.get(&sub)?.clone(), sub)));
    let Some((nonce, (name, groups), sub)) = entry else {
        return (
            StatusCode::BAD_REQUEST,
            axum::Json(json!({"error": "invalid_grant"})),
        );
    };
    let shown = d.mix_up.clone().unwrap_or(sub.clone());
    let mut claims = json!({
        "iss": idp.url, "aud": "console", "sub": shown,
        "preferred_username": name, "groups": groups, "iat": now(), "exp": now() + 600,
    });
    // Some providers repeat the nonce at a refresh, others do not.
    if let Some(nonce) = nonce.or((d.refreshes % 2 == 1).then(|| "of the sign-in".into())) {
        claims["nonce"] = json!(nonce);
    }
    let id_token = idp.sign(&claims);
    let mut answer =
        json!({"id_token": id_token, "access_token": "opaque", "token_type": "Bearer"});
    if !d.plain {
        let token = unique("refresh-token-value");
        answer["refresh_token"] = json!(token);
        d.refresh.insert(token, sub);
    }
    (StatusCode::OK, axum::Json(answer))
}
