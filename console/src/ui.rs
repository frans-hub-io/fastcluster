use axum::Router;
use franshub_http::{Csp, SpaConfig, spa_router};

#[derive(rust_embed::RustEmbed)]
#[folder = "ui/dist"]
#[allow_missing = true]
struct Ui;

const NOT_BUILT: &str = "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"color-scheme\" content=\"dark light\"><title>FastCluster</title></head><body><h1>FastCluster console</h1><p>This build does not include the web interface.</p></body></html>";

pub fn router<S: Clone + Send + Sync + 'static>() -> Router<S> {
    spa_router::<Ui, S>(SpaConfig {
        base: "/".into(),
        csp: Csp::strict(),
        immutable_prefix: "assets/".into(),
        nonce_placeholder: Some("__CSP_NONCE__".into()),
        reserved_prefixes: ["api/", "auth/", "mcp/"].map(String::from).to_vec(),
        not_built_html: NOT_BUILT.into(),
    })
}
