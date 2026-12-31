#[test]
fn the_committed_openapi_file_is_current() {
    let path = concat!(env!("CARGO_MANIFEST_DIR"), "/schemas/openapi.json");
    let committed = std::fs::read_to_string(path).unwrap();
    assert!(
        committed == fastcluster_console::openapi::json(),
        "stale: cargo run -- openapi --out schemas/openapi.json"
    );
}

#[test]
fn every_mcp_tool_of_the_specification_exists() {
    let names: Vec<String> = fastcluster_console::mcp::tools()
        .iter()
        .map(|t| t.name.to_string())
        .collect();
    assert_eq!(
        names,
        [
            "list_profiles",
            "list_clusters",
            "get_cluster",
            "get_usage",
            "list_teams",
            "create_cluster",
            "keep_cluster",
            "hand_over_cluster",
            "delete_cluster",
            "get_kubeconfig"
        ]
    );
}

/// A name that the console accepts must be one that `spec.owner` takes and that a virtual API server accepts as `sub`.
#[test]
fn the_engine_and_the_console_accept_the_same_user_names() {
    let root = concat!(env!("CARGO_MANIFEST_DIR"), "/..");
    let read = |path: &str| std::fs::read_to_string(format!("{root}/{path}")).unwrap();
    let crd = read("charts/fastcluster/templates/fastcluster.franshub.io_virtualclusters.yaml");
    let start = "self.kind != 'User' || self.name.matches('";
    let owner = crd.split(start).nth(1).unwrap().split("')").next().unwrap();
    let owner = regex::Regex::new(owner).unwrap();
    let engine = read("internal/controlplane/credentials.go");
    let sub = engine.split("claims.sub.matches('").nth(1).unwrap();
    let sub = sub.split("')").next().unwrap().replace("%%", "%");
    let sub = regex::Regex::new(&sub).unwrap();

    let mut names = vec![String::new(), "a".repeat(253), "a".repeat(254)];
    for c in (0..=0x17f_u32)
        .chain([0x212a, 0xff21])
        .filter_map(char::from_u32)
    {
        names.extend([
            format!("{c}"),
            format!("a{c}"),
            format!("{c}a"),
            format!("a{c}a"),
        ]);
    }
    let mut accepted = 0;
    for name in names {
        let console = fastcluster_console::access::owner_name_supported(&name);
        let crd = name.len() <= 253 && owner.is_match(&name);
        let server = sub.is_match(&format!("user:{name}"));
        assert_eq!((console, console), (crd, server), "{name:?}");
        accepted += usize::from(console);
    }
    assert!(accepted > 200, "{accepted}");
}

/// The console refuses at start what the resource would refuse later.
#[test]
fn the_engine_and_the_console_never_open_the_same_ranges() {
    let path = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../charts/fastcluster/templates/fastcluster.franshub.io_virtualclusters.yaml"
    );
    let crd = std::fs::read_to_string(path).unwrap();
    let rule = crd.split("!isCIDR(self) || [").nth(1).unwrap();
    let ranges = regex::Regex::new("'+([0-9a-f.:]+/[0-9]+)'+").unwrap();
    let rule = rule.split(']').next().unwrap();
    let engine: Vec<&str> = ranges
        .captures_iter(rule)
        .map(|c| c.get(1).unwrap().as_str())
        .collect();
    assert_eq!(engine, fastcluster_console::config::NEVER_OPENED);
}
