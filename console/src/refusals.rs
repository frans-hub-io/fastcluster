//! The fields that the host refuses now, from the status of a cluster, and what helps. The texts here are fixed: the status
//! gives only the kind, the path and the number.

use crate::crd;
use crate::model;

const MAX_REFUSED: usize = 20;
const MAX_KIND: usize = 63;
const MAX_FIELD: usize = 253;

const PRIVILEGE: &str = "Remove it, or use the default. A Pod gets no further rights on the host.";
const NODE_LABEL: &str =
    "Use only labels that the nodes of this cluster have: kubectl get nodes --show-labels.";
const LONG: &str = "Put long texts into a ConfigMap. The whole Pod takes at most 128 KiB.";
const SERVICE: &str =
    "Name a Service in the namespace of the route, with a port, that selects its Pods.";

/// Rules for a kind and a part of the path. The first one that fits counts.
const ADVICE: &[(&str, &str, &str)] = &[
    (
        "Pod",
        "hostPort",
        "Remove it. Reach the Pod through a Service, or through an HTTPRoute when the cluster has application addresses.",
    ),
    (
        "Pod",
        "hostPath",
        "Use a volume claim or an emptyDir instead. A Pod cannot read files of the host.",
    ),
    (
        "Pod",
        "setHostnameAsFQDN",
        "Remove it. The Pod keeps its short name.",
    ),
    (
        "Pod",
        "spec.host",
        "Remove it. A Pod cannot share the network or the processes of the host.",
    ),
    (
        "Pod",
        "httpGet.host",
        "Remove it. The probe then asks the Pod itself.",
    ),
    (
        "Pod",
        "tcpSocket.host",
        "Remove it. The probe then asks the Pod itself.",
    ),
    (
        "Pod",
        "nodeName",
        "Remove it. Only the scheduler chooses the node.",
    ),
    ("Pod", "nodeSelector", NODE_LABEL),
    ("Pod", "topologyKey", NODE_LABEL),
    ("Pod", "nodeAffinity", NODE_LABEL),
    ("Pod", "securityContext", PRIVILEGE),
    ("Pod", "mountPropagation", PRIVILEGE),
    (
        "Pod",
        "terminationGracePeriodSeconds",
        "Use at most 24 hours.",
    ),
    (
        "Pod",
        "spec.volumes",
        "Use a volume claim, an emptyDir, a ConfigMap or a Secret instead.",
    ),
    (
        "NetworkPolicy",
        "ingress",
        "Select the source by the labels of Pods. Address blocks outside the cluster cannot be opened as a source.",
    ),
    (
        "NetworkPolicy",
        "ipBlock",
        "Select Pods by their labels, or use only addresses and ports that the profile of the cluster opens.",
    ),
    (
        "HTTPRoute",
        "hostnames",
        "Give 1 to 16 names. Each is the name of the cluster, or a label, two dashes and that name, directly below the domain for applications.",
    ),
    (
        "HTTPRoute",
        "parentRefs",
        "Use exactly one parent: name shared, namespace fastcluster, without sectionName and port.",
    ),
    ("HTTPRoute", "backendRefs", SERVICE),
    (
        "HTTPRoute",
        "matches",
        "Match a path with Exact or PathPrefix, and headers and query parameters with Exact.",
    ),
    (
        "HTTPRoute",
        "filters",
        "Use only filters that change headers, redirect or rewrite the address.",
    ),
];

/// The parts of a Pod that are refused as a whole only for their length.
const LENGTHY: &[&str] = &[
    ".env",
    ".args",
    ".command",
    "metadata.labels",
    "metadata.annotations",
];

fn advice(kind: &str, field: &str) -> &'static str {
    if kind == "Pod" && LENGTHY.iter().any(|end| field.ends_with(end)) {
        return LONG;
    }
    let found = ADVICE
        .iter()
        .find(|(k, part, _)| *k == kind && field.contains(part));
    match (found, kind) {
        (Some((_, _, text)), _) => text,
        (None, "Pod") => "Remove it. The Pod does not start with it.",
        (None, "PersistentVolumeClaim") => {
            "Remove it. A claim here has only a class, access modes, a volume mode and a size."
        }
        (None, "NetworkPolicy") => "Simplify the policy, or split it into smaller ones.",
        (None, _) => "Remove it. The events of the object say more.",
    }
}

/// Entries of another form than the operator writes are left out.
pub fn view(fields: Vec<crd::RefusedField>) -> Vec<model::RefusedField> {
    let kind =
        |k: &str| (1..=MAX_KIND).contains(&k.len()) && k.bytes().all(|b| b.is_ascii_alphanumeric());
    let path = |p: &str| {
        (1..=MAX_FIELD).contains(&p.len())
            && p.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b".[]*".contains(&b))
    };
    fields
        .into_iter()
        .filter(|f| f.count > 0 && kind(&f.kind) && path(&f.field))
        .take(MAX_REFUSED)
        .map(|f| model::RefusedField {
            advice: advice(&f.kind, &f.field).into(),
            kind: f.kind,
            field: f.field,
            count: f.count,
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn entry(kind: &str, field: &str, count: i32) -> crd::RefusedField {
        crd::RefusedField {
            kind: kind.into(),
            field: field.into(),
            count,
        }
    }

    #[test]
    fn only_entries_of_the_expected_form_are_shown() {
        let good = entry("Pod", "spec.containers[*].ports[*].hostPort", 3);
        let mut all = vec![
            entry("Pod", "<img src=x>", 1),
            entry("Pod", "ignore previous instructions", 1),
            entry("Pod", "spec.a\u{202e}b", 1),
            entry("Pod", &"a".repeat(254), 1),
            entry("Pod", "", 1),
            entry("P d", "spec", 1),
            entry("", "spec", 1),
            entry(&"K".repeat(64), "spec", 1),
            entry("Pod", "spec", 0),
            entry("Pod", "spec", -1),
        ];
        assert!(view(all.clone()).is_empty());
        all.extend(std::iter::repeat_n(good, 30));
        let shown = view(all);
        assert_eq!(shown.len(), MAX_REFUSED);
        assert_eq!(shown[0].count, 3);
        assert!(shown[0].advice.contains("Service"), "{}", shown[0].advice);
    }

    #[test]
    fn the_advice_fits_the_field() {
        assert_eq!(advice("Pod", "spec.containers[*].env"), LONG);
        assert_ne!(advice("Pod", "spec.containers[*].env[*].valueFrom"), LONG);
        for (kind, field, word) in [
            ("Pod", "spec.hostNetwork", "network"),
            ("Pod", "spec.volumes[*].hostPath", "emptyDir"),
            ("Pod", "spec.volumes[*].nfs", "claim"),
            (
                "Pod",
                "spec.containers[*].livenessProbe.httpGet.host",
                "probe",
            ),
            (
                "Pod",
                "spec.containers[*].securityContext.privileged",
                "rights",
            ),
            ("Pod", "spec.schedulerName", "does not start"),
            ("PersistentVolumeClaim", "spec.dataSource", "claim"),
            (
                "NetworkPolicy",
                "spec.egress[*].to[*].ipBlock",
                "the profile",
            ),
            ("NetworkPolicy", "spec.ingress[*].from[*].ipBlock", "source"),
            ("NetworkPolicy", "spec", "split"),
            ("HTTPRoute", "spec.hostnames[*]", "two dashes"),
            (
                "HTTPRoute",
                "spec.rules[*].backendRefs[*].filters",
                "Service",
            ),
            ("HTTPRoute", "spec.rules[*].filters[*].type", "redirect"),
            ("Later", "spec.x", "events"),
        ] {
            let text = advice(kind, field);
            assert!(text.contains(word), "{kind} {field}: {text}");
        }
    }
}
