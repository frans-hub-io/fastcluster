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
