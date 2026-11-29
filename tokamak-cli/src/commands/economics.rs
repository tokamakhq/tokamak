use crate::config::{load_tokamak_config, TokamakConfig};
use crate::http::{api_get, api_post};
use serde_json::{json, Value};

pub fn request(
    config: &TokamakConfig,
    method: &str,
    path: &str,
    body: Value,
) -> Result<Value, String> {
    let response = if method == "GET" {
        api_get(path, config)?
    } else {
        api_post(path, config, &body)?
    };
    if !response.ok {
        return Err(format!(
            "Economic reporting failed (HTTP {}): {}",
            response.status, response.data
        ));
    }
    Ok(response.data)
}

fn run_path(id: &str) -> Result<String, String> {
    if id.len() != 36 || !id.bytes().all(|c| c.is_ascii_hexdigit() || c == b'-') {
        return Err("Invalid run ID".into());
    }
    Ok(format!("/v1/workload-runs/{id}"))
}

pub fn command(sub: &clap::ArgMatches) -> Result<(), String> {
    let config = load_tokamak_config()?;
    let value = match sub.subcommand() {
        Some(("record", args)) => {
            let path = args.get_one::<String>("file").ok_or("--file is required")?;
            let bytes = std::fs::read(path).map_err(|e| e.to_string())?;
            if bytes.len() > 256 * 1024 {
                return Err("Outcome report exceeds 256 KiB".into());
            }
            let body = serde_json::from_slice(&bytes).map_err(|e| e.to_string())?;
            request(&config, "POST", "/v1/outcomes", body)?
        }
        Some(("begin", args)) => request(
            &config,
            "POST",
            "/v1/workload-runs",
            json!({"external_id":args.get_one::<String>("external-id"),"workload":args.get_one::<String>("workload"),"acceptance":args.get_one::<String>("acceptance")}),
        )?,
        Some(("show", args)) => request(
            &config,
            "GET",
            &run_path(args.get_one::<String>("id").ok_or("--id is required")?)?,
            Value::Null,
        )?,
        Some(("end", args)) => request(
            &config,
            "POST",
            &format!(
                "{}/end",
                run_path(args.get_one::<String>("id").ok_or("--id is required")?)?
            ),
            json!({"state":args.get_one::<String>("state")}),
        )?,
        _ => return Err("Select a reporting subcommand".into()),
    };
    println!(
        "{}",
        serde_json::to_string_pretty(&value).map_err(|e| e.to_string())?
    );
    Ok(())
}

pub fn begin_orchestration() -> Result<(TokamakConfig, String), String> {
    let config = load_tokamak_config()?;
    let at = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_err(|e| e.to_string())?
        .as_nanos();
    let response = request(
        &config,
        "POST",
        "/v1/workload-runs",
        json!({"external_id":format!("cli:{}:{at}",std::process::id()),"workload":"agentic/code","acceptance":"Orchestrator completes configured validation"}),
    )?;
    let id = response
        .get("id")
        .and_then(Value::as_str)
        .ok_or("Server returned no run ID")?
        .to_string();
    run_path(&id)?;
    Ok((config, id))
}

pub fn end_orchestration(config: &TokamakConfig, id: &str, success: bool) -> Result<(), String> {
    request(
        config,
        "POST",
        &format!("{}/end", run_path(id)?),
        json!({"state":if success {"completed"} else {"failed"}}),
    )?;
    Ok(())
}

#[cfg(test)]
mod tests {
    #[test]
    fn run_ids_cannot_change_route() {
        assert!(super::run_path("../../outcomes").is_err());
        assert!(super::run_path("448a1b96-e742-4ffc-91fd-d9811333743f").is_ok());
    }
}
