use tabled::builder::Builder;
use ync::{
    display::{self, KeyValue},
    metrics::format_number,
    output,
};

use super::{address_text, adoption_name, availability_name, cleanup_phase_name, observed, pb, serving};

pub fn endpoint(address: &str, port: Option<u32>) -> String {
    match port {
        None => address.to_owned(),
        Some(port) if address.contains(':') => format!("[{address}]:{port}"),
        Some(port) => format!("{address}:{port}"),
    }
}

fn headline(text: &str, good: Option<bool>) {
    if !output::is_colored() {
        println!("{text}");
        return;
    }
    let paint = match good {
        Some(true) => output::paint_ok,
        Some(false) => output::paint_error,
        None => output::paint_warning,
    };
    println!("{}", paint(text));
}

fn yes_no(value: Option<bool>) -> &'static str {
    match value {
        Some(true) => "yes",
        Some(false) => "no",
        None => "-",
    }
}

pub fn reals(rows: &[pb::RealRuntime]) {
    if rows.is_empty() {
        output::empty(format_args!("no reals on this page"));
        return;
    }
    let mut table = Builder::new();
    table.push_record([
        "Real",
        "Admin",
        "Health data",
        "Eligible",
        "Effective",
        "Weight",
        "Selector weight",
    ]);
    for item in rows {
        let key = item
            .real
            .as_ref()
            .and_then(|r| r.key.as_ref())
            .expect("validated real key");
        table.push_record([
            endpoint(&address_text(&key.destination_address), key.port),
            match item.admin_enabled {
                Some(true) => "enabled",
                Some(false) => "disabled",
                None => "-",
            }
            .to_owned(),
            availability_name(item.health).to_owned(),
            yes_no(item.health_eligible).to_owned(),
            yes_no(item.effective_enabled).to_owned(),
            observed(item.configured_weight),
            observed(item.selector_weight),
        ]);
    }
    display::print_table(table.build());
}

pub fn status(page: &pb::VsStatusPage, name: &str, parent: &str, retained: bool) {
    let ready = serving(page, retained);
    let status = match ready {
        _ if retained => "cleanup pending",
        Some(true) => "ready",
        Some(false) => "not ready",
        None => "readiness unknown",
    };
    headline(&format!("{name}: {status}"), ready);

    let mut summary = KeyValue::new();
    if let Some(state) = page.vs_state.as_ref().filter(|_| !retained) {
        let blockers = state
            .readiness
            .iter()
            .filter(|g| {
                g.scope() != pb::ReadinessScope::Serving
                    && g.availability() == pb::Availability::Available
                    && g.ready == Some(false)
            })
            .map(|g| {
                g.scope()
                    .as_str_name()
                    .trim_start_matches("READINESS_SCOPE_")
                    .to_lowercase()
            })
            .collect::<Vec<_>>();
        if !blockers.is_empty() {
            summary = summary.row("Not ready", blockers.join(", "));
        }
        if ready == Some(false)
            && state.readiness.iter().any(|g| {
                g.scope() == pb::ReadinessScope::Publication && g.availability() == pb::Availability::Unavailable
            })
        {
            summary = summary.row("Publication", "unavailable");
        }
        summary = summary.row("Front slots", format_number(state.front_slots.into()));
        if let Some(occupied) = state.front_occupied_slots {
            summary = summary.row("Occupied", format_number(occupied.into()));
        }
        if let Some(slots) = state.back_slots {
            summary = summary.row("Back slots", format_number(slots.into()));
        }
        if let Some(wlc) = &state.wlc
            && wlc.availability() != pb::Availability::NotApplicable
        {
            let freshness = if wlc.availability() == pb::Availability::Available {
                wlc.freshness()
                    .as_str_name()
                    .trim_start_matches("WLC_FRESHNESS_")
                    .to_lowercase()
            } else {
                availability_name(wlc.availability).to_owned()
            };
            summary = summary.row("WLC", freshness);
        }
    }
    if let Some(cleanup) = page.vs_state.as_ref().and_then(|s| s.cleanup.as_ref())
        && cleanup.availability() == pb::Availability::Available
        && let Some(phase) = cleanup_phase_name(cleanup.phase)
    {
        summary = summary.row("Cleanup", phase);
        if let Some(bytes) = cleanup.retained_bytes {
            summary = summary.row("Retained bytes", format_number(bytes));
        }
    }
    summary = summary.row("Parent", parent);
    if !retained {
        let enabled = page.reals.iter().filter(|r| r.effective_enabled == Some(true)).count();
        let unknown = page.reals.iter().filter(|r| r.effective_enabled.is_none()).count();
        let mut reals = format!("{enabled} effective / {}", page.reals.len());
        if unknown > 0 {
            reals.push_str(&format!(" ({unknown} unknown)"));
        }
        summary = summary.row("Reals on page", reals);
    }
    summary.print();
    if !retained {
        counters(&page.groups, b"vs");
    }
}

pub fn publication(page: &pb::PublicationStatusPage, name: &str) {
    let good = match page.adoption() {
        pb::Adoption::Adopted => Some(true),
        pb::Adoption::Unavailable => Some(false),
        _ => None,
    };
    headline(&format!("{name}: {}", adoption_name(page.adoption)), good);
    let adopted = page
        .workers
        .iter()
        .filter(|w| w.adoption() == pb::Adoption::Adopted)
        .count();
    KeyValue::new()
        .row("Workers on page", format!("{adopted} adopted / {}", page.workers.len()))
        .print();
    counters(&page.groups, b"module");
}

fn counters(groups: &[pb::CounterGroup], id: &[u8]) {
    let Some(group) = groups.iter().find(|g| g.semantic_id == id) else {
        return;
    };
    if group.availability() != pb::Availability::Available {
        KeyValue::new()
            .row("Counters", availability_name(group.availability))
            .print();
        return;
    }
    let mut table = Builder::new();
    for value in &group.values {
        if !matches!(value.metric.as_str(), "incoming" | "forwarded" | "drop" | "rx" | "tx")
            && value.packets.unwrap_or_default() == 0
            && value.bytes.unwrap_or_default() == 0
        {
            continue;
        }
        if table.count_records() == 0 {
            table.push_record(["Counter", "Packets", "Bytes"]);
        }
        table.push_record([
            display::escape_wire_text(&value.metric),
            observed(value.packets.map(format_number)),
            observed(value.bytes.map(format_number)),
        ]);
    }
    super::print_rows(table);
}
