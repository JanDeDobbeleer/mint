use base64::{engine::general_purpose::STANDARD, Engine};
use mxc_sdk::v1::{
    self,
    configs::{SeatbeltConfig, WslcConfig},
    ContainerRequest, Containment, FilesystemPolicy, NetworkAction, NetworkEgressPolicy,
    NetworkIngressPolicy, NetworkPolicy, WaitResult,
};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    io::{self, Read, Write},
    sync::{
        atomic::{AtomicBool, AtomicU64, Ordering},
        Arc,
    },
    thread,
    time::{Duration, Instant},
};

mod local_paths;
#[cfg(all(test, feature = "wslc", target_os = "windows"))]
mod wslc_cert;

const VERSION: &str = "mint-mxc-v3";
const SDK_REV: &str = "c66201839d63cae2239db5e92f1f1d6076cf5181";
const WSLC_IMAGE_SHA256: &str = "a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636";
const WSLC_DLL_SHA256: &str = "5420d3219d9e06b7f4df74075ab7d95a6614052cce8164874d7bee5a68f71b63";
const WSLC_IMAGE_NAME: &str =
    "mint-wslc-offline:a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636";
const WSLC_INIT: &str = "/usr/local/libexec/mint-offline-init";
const MAX_FRAME: usize = 2 * 1024 * 1024;
const MAX_OUTPUT: usize = 512 * 1024;
type Capture = thread::JoinHandle<(Vec<u8>, bool, Option<String>)>;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Request {
    version: String,
    operation: String,
    backend: String,
    #[serde(default)]
    image: String,
    #[serde(default)]
    image_tar: String,
    #[serde(default)]
    storage_path: String,
    #[serde(default)]
    path: String,
    #[serde(default)]
    args: Vec<String>,
    #[serde(default)]
    dir: String,
    #[serde(default)]
    env: BTreeMap<String, String>,
    #[serde(default)]
    readonly: Vec<String>,
    #[serde(default)]
    readwrite: Vec<String>,
    #[serde(default)]
    denied: Vec<String>,
    #[serde(default)]
    input: String,
    #[serde(default)]
    wall_ms: u64,
    #[serde(default)]
    stall_ms: u64,
    #[serde(default)]
    cpus: u32,
    #[serde(default)]
    memory_mb: u64,
    /// The caller accepts that `processcontainer` shares the host kernel and does not attest denial of
    /// device paths. Required for that backend and ignored by every other one.
    #[serde(default)]
    accept_host_isolation: bool,
    /// Grants internet egress (never private-network or host-loopback traffic). Only the host
    /// `processcontainer` supports it, and only together with `accept_host_isolation`.
    #[serde(default)]
    online: bool,
}

#[derive(Serialize)]
struct Response {
    version: &'static str,
    sdk_revision: &'static str,
    stage: &'static str,
    error: Option<String>,
    exit_code: i32,
    stdout: String,
    stderr: String,
    truncated: bool,
}

impl Response {
    fn new() -> Self {
        Self {
            version: VERSION,
            sdk_revision: SDK_REV,
            stage: "result",
            error: None,
            exit_code: 0,
            stdout: String::new(),
            stderr: String::new(),
            truncated: false,
        }
    }
}

fn offline_network() -> NetworkPolicy {
    NetworkPolicy {
        egress: Some(NetworkEgressPolicy {
            default: Some(NetworkAction::Deny),
            ..Default::default()
        }),
        ingress: Some(NetworkIngressPolicy {
            default: Some(NetworkAction::Deny),
            host_loopback: Some(NetworkAction::Deny),
        }),
        runtime_config: None,
    }
}

/// Internet egress only: PSEC grants `internetClient` and no private-network capability, and host loopback stays
/// denied.
fn online_network() -> NetworkPolicy {
    NetworkPolicy {
        egress: Some(NetworkEgressPolicy {
            default: Some(NetworkAction::Allow),
            ..Default::default()
        }),
        ingress: Some(NetworkIngressPolicy {
            default: Some(NetworkAction::Deny),
            host_loopback: Some(NetworkAction::Deny),
        }),
        runtime_config: None,
    }
}

fn require_online_support(req: &Request) -> Result<(), String> {
    if req.online && !(req.backend == "processcontainer" && req.accept_host_isolation) {
        return Err(
            "online execution is only supported by the host processcontainer with accept_host_isolation".into(),
        );
    }
    Ok(())
}

fn windows_quote(s: &str) -> String {
    if !s.is_empty() && !s.chars().any(|c| c == '"' || c == ' ' || c == '\t') {
        return s.to_string();
    }
    let mut out = String::from("\"");
    let mut slashes = 0;
    for ch in s.chars() {
        if ch == '\\' {
            slashes += 1;
            continue;
        }
        if ch == '"' {
            out.push_str(&"\\".repeat(slashes * 2 + 1));
        } else {
            out.push_str(&"\\".repeat(slashes));
        }
        slashes = 0;
        out.push(ch);
    }
    out.push_str(&"\\".repeat(slashes * 2));
    out.push('"');
    out
}

fn posix_quote(s: &str) -> String {
    format!("'{}'", s.replace('\'', "'\\''"))
}

fn compile(req: &Request) -> Result<ContainerRequest, String> {
    if req.path.is_empty() || req.path.contains('\0') || req.args.iter().any(|a| a.contains('\0')) {
        return Err("invalid command".into());
    }
    if req.dir.contains('\0')
        || req.env.iter().any(|(k, v)| {
            k.is_empty()
                || !k.bytes().enumerate().all(|(i, c)| {
                    c == b'_' || c.is_ascii_alphabetic() || (i > 0 && c.is_ascii_digit())
                })
                || v.contains('\0')
                || forbidden_env(k)
                || (req.backend == "wslc" && !wslc_env(k))
        })
    {
        return Err("invalid environment or working directory".into());
    }
    local_paths::validate(req)?;
    let words = (req.backend == "wslc")
        .then_some(WSLC_INIT)
        .into_iter()
        .chain(std::iter::once(req.path.as_str()))
        .chain(req.args.iter().map(String::as_str));
    let command = if req.backend == "processcontainer" {
        words.map(windows_quote).collect::<Vec<_>>().join(" ")
    } else {
        format!(
            "exec {}",
            words.map(posix_quote).collect::<Vec<_>>().join(" ")
        )
    };
    let containment = match req.backend.as_str() {
        "processcontainer" => Containment::Process,
        "bubblewrap" => Containment::Bubblewrap,
        "seatbelt" => Containment::Seatbelt(SeatbeltConfig::default()),
        "wslc" => {
            if !cfg!(feature = "wslc")
                || req.image.is_empty()
                || req.image_tar.is_empty()
                || req.storage_path.is_empty()
            {
                return Err("WSLC requires a WSLC-enabled helper and explicitly staged image, tar and storage".into());
            }
            Containment::Wslc(WslcConfig {
                image: req.image.clone(),
                image_tar_path: Some(req.image_tar.clone()),
                storage_path: Some(req.storage_path.clone()),
                cpu_count: (req.cpus != 0).then_some(req.cpus),
                memory_mb: (req.memory_mb != 0).then_some(req.memory_mb),
                ..Default::default()
            })
        }
        _ => return Err("unsupported backend".into()),
    };
    if req.backend != "wslc"
        && (!req.image.is_empty() || !req.image_tar.is_empty() || !req.storage_path.is_empty())
    {
        return Err("image settings are only supported by WSLC".into());
    }
    if req.backend != "wslc" && (req.cpus != 0 || req.memory_mb != 0) {
        return Err("unsupported CPU or memory quota".into());
    }
    if req.memory_mb > u32::MAX as u64 {
        return Err("WSLC memory quota is too large".into());
    }
    let mut result = ContainerRequest::new(command);
    result.containment = containment;
    require_online_support(req)?;
    result.network = Some(if req.online {
        online_network()
    } else {
        offline_network()
    });
    result.filesystem = Some(FilesystemPolicy {
        readonly_paths: req.readonly.clone(),
        readwrite_paths: req.readwrite.clone(),
        denied_paths: req.denied.clone(),
        ..Default::default()
    });
    result.environment = Some(
        req.env
            .iter()
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect(),
    );
    result.inherit_default_environment = Some(false);
    if !req.dir.is_empty() {
        result.working_directory = Some(req.dir.clone());
    }
    Ok(result)
}

fn forbidden_env(key: &str) -> bool {
    let k = key.to_ascii_uppercase();
    k.contains("PROXY")
        || k.contains("TOKEN")
        || k.contains("SECRET")
        || k.contains("CREDENTIAL")
        || k.contains("PASSWORD")
        || k.contains("_KEY")
        || [
            "AWS_",
            "AZURE_",
            "GOOGLE_",
            "GITHUB_",
            "GH_",
            "OPENAI_",
            "ANTHROPIC_",
            "COPILOT_",
        ]
        .iter()
        .any(|prefix| k.contains(prefix))
        || k == "HOME"
        || k == "USERPROFILE"
        || k == "KUBECONFIG"
        || k == "SSH_AUTH_SOCK"
        || k == "GIT_ASKPASS"
        || k == "SSH_ASKPASS"
}

fn wslc_env(key: &str) -> bool {
    matches!(
        key,
        "PATH"
            | "TMP"
            | "TEMP"
            | "TMPDIR"
            | "GOROOT"
            | "GOCACHE"
            | "GOPATH"
            | "GOMODCACHE"
            | "GOTMPDIR"
            | "GOENV"
            | "GOWORK"
            | "GOTOOLCHAIN"
            | "GOSUMDB"
            | "GOFLAGS"
            | "GOOS"
            | "GOARCH"
            | "CGO_ENABLED"
            | "LANG"
            | "LC_ALL"
            | "LC_CTYPE"
            | "TERM"
            | "NO_COLOR"
            | "CI"
            | "TZ"
    )
}

fn check_wslc_image(req: &Request) -> Result<(), String> {
    if !cfg!(all(
        target_os = "windows",
        target_arch = "aarch64",
        feature = "wslc"
    )) {
        return Err("WSLC offline profile requires Windows ARM64 and a WSLC-enabled helper".into());
    }
    let nonce = req.image.strip_prefix(WSLC_IMAGE_NAME).unwrap_or("");
    if nonce.len() != 33
        || !nonce.starts_with('-')
        || !nonce[1..]
            .bytes()
            .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_uppercase())
    {
        return Err("WSLC image name does not match the certified image".into());
    }
    if sha256_file(std::path::Path::new(&req.image_tar))? != WSLC_IMAGE_SHA256 {
        return Err("WSLC image does not match the certified SHA-256".into());
    }
    Ok(())
}

fn sha256_file(path: &std::path::Path) -> Result<String, String> {
    let mut image = std::fs::File::open(path).map_err(|e| format!("cannot read file: {e}"))?;
    let mut digest = Sha256::new();
    let mut buf = [0; 65536];
    loop {
        let n = image
            .read(&mut buf)
            .map_err(|e| format!("cannot hash file: {e}"))?;
        if n == 0 {
            break;
        }
        digest.update(&buf[..n]);
    }
    Ok(digest
        .finalize()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect())
}

fn check_wslc_dll() -> Result<(), String> {
    let executable = std::env::current_exe().map_err(|_| "cannot locate helper")?;
    let directory = executable
        .parent()
        .ok_or("cannot locate helper directory")?;
    check_wslc_dll_at(&directory.join("wslcsdk.dll"))
}

fn check_wslc_dll_at(path: &std::path::Path) -> Result<(), String> {
    if sha256_file(path)? != WSLC_DLL_SHA256 {
        return Err("WSLC SDK DLL does not match the certified SHA-256".into());
    }
    Ok(())
}

#[cfg(any(
    test,
    all(target_os = "windows", target_arch = "aarch64", feature = "wslc")
))]
fn certified_wsl_version(output: &str) -> bool {
    let mut lines = output.lines();
    let version = lines.next().unwrap_or("");
    let kernel = lines.next().unwrap_or("");
    version.split_whitespace().any(|part| part == "3.0.5.0")
        && kernel.split_whitespace().any(|part| part == "6.18.58.1-1")
}

#[cfg(all(target_os = "windows", target_arch = "aarch64", feature = "wslc"))]
fn check_wslc_host() -> Result<(), String> {
    use std::{process::Stdio, thread::sleep};
    let system = std::env::var_os("SystemRoot").ok_or("missing SystemRoot")?;
    let executable = std::path::Path::new(&system)
        .join("System32")
        .join("wsl.exe");
    let mut child = std::process::Command::new(executable)
        .arg("--version")
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|e| format!("cannot query WSL version: {e}"))?;
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        match child.try_wait() {
            Ok(Some(status)) => {
                if !status.success() {
                    return Err("cannot query WSL version".into());
                }
                break;
            }
            Ok(None) if Instant::now() < deadline => sleep(Duration::from_millis(20)),
            _ => {
                let _ = child.kill();
                let _ = child.wait();
                return Err("WSL version query failed or timed out".into());
            }
        }
    }
    let mut bytes = Vec::new();
    child
        .stdout
        .take()
        .ok_or("missing WSL version output")?
        .take(8192)
        .read_to_end(&mut bytes)
        .map_err(|_| "cannot read WSL version")?;
    if bytes.len() % 2 != 0 {
        return Err("invalid WSL version output".into());
    }
    let words: Vec<u16> = bytes
        .chunks_exact(2)
        .map(|pair| u16::from_le_bytes([pair[0], pair[1]]))
        .collect();
    if !certified_wsl_version(&String::from_utf16_lossy(&words)) {
        return Err("WSLC profile requires WSL 3.0.5.0 and kernel 6.18.58.1-1".into());
    }
    Ok(())
}

#[cfg(not(all(target_os = "windows", target_arch = "aarch64", feature = "wslc")))]
fn check_wslc_host() -> Result<(), String> {
    Err("WSLC profile requires Windows ARM64".into())
}

fn check(req: &Request, policy: &ContainerRequest) -> Result<(), String> {
    if req.version != VERSION {
        return Err("protocol version mismatch".into());
    }
    if req.backend == "wslc" {
        check_wslc_image(req)?;
        check_wslc_dll()?;
        check_wslc_host()?;
    }
    #[cfg(target_os = "windows")]
    if req.backend == "processcontainer" {
        let probe = v1::probe(Some(policy)).map_err(|e| e.to_string())?;
        if let Some(error) = probe.error {
            return Err(error);
        }
        if probe.tier != Some("base-container") {
            return Err("native PSEC unavailable".into());
        }
        if !req.denied.is_empty() && !probe.probes.base_container_supports_deny_paths {
            return Err("native denied paths unavailable".into());
        }
        return Ok(());
    }
    if !v1::available_backends()
        .iter()
        .any(|b| b.backend == req.backend)
    {
        return Err(format!("backend {} unavailable", req.backend));
    }
    let _ = policy;
    Ok(())
}

fn require_offline_isolation(backend: &str, accept_host_isolation: bool) -> Result<(), String> {
    let reason = match backend {
        "processcontainer" if accept_host_isolation => return Ok(()),
        "processcontainer" => "PSEC does not attest denial of synthesized UNC and device paths",
        "wslc"
            if cfg!(all(
                target_os = "windows",
                target_arch = "aarch64",
                feature = "wslc"
            )) =>
        {
            return Ok(())
        }
        "wslc" => "only the Windows ARM64 confined image profile is certified",
        "bubblewrap" => "baseline host mounts and indirect network access are not certified",
        "seatbelt" => "system filesystem and brokered network access are not certified",
        _ => return Err("unsupported backend".into()),
    };
    Err(format!(
        "backend {backend} blocked: offline isolation is not certified: {reason}"
    ))
}

fn capture(
    mut reader: Box<dyn Read + Send>,
    started: Instant,
    activity: Arc<AtomicU64>,
) -> Capture {
    thread::spawn(move || {
        let mut result = Vec::new();
        let mut truncated = false;
        let mut buf = [0; 8192];
        loop {
            match reader.read(&mut buf) {
                Ok(0) => break,
                Ok(n) => {
                    activity.store(started.elapsed().as_millis() as u64 + 1, Ordering::Relaxed);
                    let keep = n.min(MAX_OUTPUT.saturating_sub(result.len()));
                    result.extend_from_slice(&buf[..keep]);
                    truncated |= keep < n;
                }
                Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
                Err(e) => return (result, truncated, Some(e.to_string())),
            }
        }
        (result, truncated, None)
    })
}

fn execute(req: Request) -> Response {
    let mut response = Response::new();
    let run = || -> Result<(i32, Vec<u8>, Vec<u8>, bool), String> {
        if req.version != VERSION {
            return Err("protocol version mismatch".into());
        }
        require_offline_isolation(&req.backend, req.accept_host_isolation)?;
        let policy = compile(&req)?;
        check(&req, &policy)?;
        if req.operation == "probe" {
            return Ok((0, Vec::new(), Vec::new(), false));
        }
        if req.operation != "exec" {
            return Err("unsupported operation".into());
        }
        let input = STANDARD
            .decode(&req.input)
            .map_err(|_| "invalid input encoding")?;
        let mut ready = Response::new();
        ready.stage = "ready";
        write_response(&ready).map_err(|e| format!("cannot report readiness: {e}"))?;
        let mut ack = [0];
        io::stdin()
            .read_exact(&mut ack)
            .map_err(|_| "owner disconnected before start")?;
        if ack[0] != 0xa5 {
            return Err("invalid owner acknowledgement".into());
        }
        let owner_gone = Arc::new(AtomicBool::new(false));
        let owner = owner_gone.clone();
        thread::spawn(move || {
            let mut b = [0; 1];
            let _ = io::stdin().read(&mut b);
            owner.store(true, Ordering::Release);
        });
        if owner_gone.load(Ordering::Acquire) {
            return Err("owner disconnected".into());
        }
        let mut process = v1::spawn(policy, Default::default()).map_err(|e| e.to_string())?;
        if owner_gone.load(Ordering::Acquire) {
            process
                .kill()
                .map_err(|e| format!("boundary kill failed: {e}"))?;
            process
                .wait()
                .map_err(|e| format!("boundary cleanup failed: {e}"))?;
            return Err("owner disconnected".into());
        }
        let mut started_frame = Response::new();
        started_frame.stage = "started";
        if let Err(error) = write_response(&started_frame) {
            process
                .kill()
                .map_err(|e| format!("boundary kill failed: {e}"))?;
            process
                .wait()
                .map_err(|e| format!("boundary cleanup failed: {e}"))?;
            return Err(format!("cannot report startup: {error}"));
        }
        let started = Instant::now();
        let activity = Arc::new(AtomicU64::new(1));
        let stdout_closer = process.stdout_closer();
        let stderr_closer = process.stderr_closer();
        let stdout = process
            .take_stdout()
            .map(|s| capture(s, started, activity.clone()));
        let stderr = process
            .take_stderr()
            .map(|s| capture(s, started, activity.clone()));
        let stdin = process.take_stdin();
        if stdin.is_none() && (!input.is_empty() || req.backend == "wslc") {
            process
                .kill()
                .map_err(|e| format!("boundary kill failed: {e}"))?;
            process
                .wait()
                .map_err(|e| format!("boundary cleanup failed: {e}"))?;
            return Err("backend does not support stdin".into());
        }
        let wslc = req.backend == "wslc";
        let input_writer = thread::spawn(move || -> io::Result<()> {
            if let Some(mut stdin) = stdin {
                if wslc {
                    stdin.write_all(&[0xa5])?;
                }
                stdin.write_all(&input)?;
            }
            Ok(())
        });
        let mut termination = None;
        loop {
            match process.try_wait() {
                Ok(Some(_)) => break,
                Ok(None) => {}
                Err(e) => {
                    termination = Some(format!("wait failed: {e}"));
                    break;
                }
            }
            let elapsed = started.elapsed().as_millis() as u64;
            if owner_gone.load(Ordering::Acquire) {
                termination = Some("owner disconnected".to_string());
            } else if req.wall_ms > 0 && elapsed >= req.wall_ms {
                termination = Some("wall-clock timeout".to_string());
            } else if req.stall_ms > 0
                && elapsed.saturating_sub(activity.load(Ordering::Relaxed).saturating_sub(1))
                    >= req.stall_ms
            {
                termination = Some("stall timeout".to_string());
            }
            if termination.is_some() {
                break;
            }
            thread::sleep(Duration::from_millis(20));
        }
        let kill_error = if termination.is_some() {
            process.kill().err()
        } else {
            None
        };
        let outcome = process
            .wait()
            .map_err(|e| format!("boundary cleanup failed: {e}"))?;
        let warnings = process.warnings();
        drop(process);
        let drain_deadline = Instant::now() + Duration::from_secs(2);
        while Instant::now() < drain_deadline
            && (stdout.as_ref().is_some_and(|t| !t.is_finished())
                || stderr.as_ref().is_some_and(|t| !t.is_finished()))
        {
            thread::sleep(Duration::from_millis(10));
        }
        if termination.is_some()
            || stdout.as_ref().is_some_and(|t| !t.is_finished())
            || stderr.as_ref().is_some_and(|t| !t.is_finished())
        {
            if let Some(closer) = stdout_closer {
                closer.close();
            }
            if let Some(closer) = stderr_closer {
                closer.close();
            }
            let deadline = Instant::now() + Duration::from_secs(1);
            while Instant::now() < deadline
                && (stdout.as_ref().is_some_and(|t| !t.is_finished())
                    || stderr.as_ref().is_some_and(|t| !t.is_finished()))
            {
                thread::sleep(Duration::from_millis(10));
            }
        }
        let join = |thread: Option<Capture>| -> Result<(Vec<u8>, bool), String> {
            match thread {
                None => Ok((Vec::new(), false)),
                Some(t) => {
                    if !t.is_finished() {
                        return Err("output stream did not close after boundary cleanup".into());
                    }
                    let (data, truncated, error) =
                        t.join().map_err(|_| "output reader panicked")?;
                    if let Some(error) = error {
                        return Err(format!("output read failed: {error}"));
                    }
                    Ok((data, truncated))
                }
            }
        };
        let (out, trunc_out) = join(stdout)?;
        let (err, trunc_err) = join(stderr)?;
        if let Some(error) = kill_error {
            return Err(format!("boundary kill failed: {error}"));
        }
        if let Some(reason) = termination {
            return Err(reason);
        }
        if !input_writer.is_finished() {
            return Err("stdin did not close after boundary cleanup".into());
        }
        input_writer
            .join()
            .map_err(|_| "stdin writer panicked")?
            .map_err(|e| format!("stdin delivery failed: {e}"))?;
        if !warnings.is_empty() {
            return Err(format!("MXC warnings: {}", warnings.join("; ")));
        }
        match outcome {
            WaitResult::Exited(code) => Ok((code, out, err, trunc_out || trunc_err)),
            WaitResult::TimedOut => Err("SDK timeout".into()),
        }
    };
    match run() {
        Ok((code, out, err, truncated)) => {
            response.exit_code = code;
            response.stdout = STANDARD.encode(out);
            response.stderr = STANDARD.encode(err);
            response.truncated = truncated;
        }
        Err(error) => response.error = Some(error),
    }
    response
}

fn read_request(mut input: impl Read) -> io::Result<Request> {
    let mut header = [0; 4];
    input.read_exact(&mut header)?;
    let size = u32::from_be_bytes(header) as usize;
    if size == 0 || size > MAX_FRAME {
        return Err(io::Error::other("invalid frame size"));
    }
    let mut body = vec![0; size];
    input.read_exact(&mut body)?;
    serde_json::from_slice(&body).map_err(io::Error::other)
}

fn write_response(response: &Response) -> io::Result<()> {
    let response = serde_json::to_vec(response).map_err(io::Error::other)?;
    if response.len() > MAX_FRAME {
        return Err(io::Error::other("response too large"));
    }
    let mut output = io::stdout().lock();
    output.write_all(&(response.len() as u32).to_be_bytes())?;
    output.write_all(&response)?;
    output.flush()
}

fn main() -> io::Result<()> {
    let request = read_request(io::stdin().lock())?;
    write_response(&execute(request))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn uncertified_backends_cannot_start() {
        for backend in ["processcontainer", "bubblewrap", "seatbelt"] {
            let req: Request = serde_json::from_value(serde_json::json!({
                "version": VERSION,
                "operation": "exec",
                "backend": backend,
                "path": "/bin/true"
            }))
            .unwrap();
            let response = execute(req);
            assert!(response
                .error
                .unwrap()
                .contains("offline isolation is not certified"));
            assert_eq!(response.stage, "result");
        }
        if !cfg!(all(
            target_os = "windows",
            target_arch = "aarch64",
            feature = "wslc"
        )) {
            assert!(require_offline_isolation("wslc", true).is_err());
        }
    }

    #[test]
    fn online_execution_needs_the_host_container_and_its_opt_in() {
        let request = |backend: &str, accept: bool| -> Request {
            serde_json::from_value(serde_json::json!({
                "version": VERSION,
                "operation": "exec",
                "backend": backend,
                "path": "/bin/true",
                "online": true,
                "accept_host_isolation": accept
            }))
            .unwrap()
        };
        assert!(require_online_support(&request("processcontainer", true)).is_ok());
        assert!(require_online_support(&request("processcontainer", false)).is_err());
        for backend in ["wslc", "bubblewrap", "seatbelt"] {
            assert!(require_online_support(&request(backend, true)).is_err());
        }
        let offline: Request = serde_json::from_value(serde_json::json!({
            "version": VERSION, "operation": "exec", "backend": "wslc", "path": "/bin/true"
        }))
        .unwrap();
        assert!(
            require_online_support(&offline).is_ok(),
            "offline requests are unaffected"
        );
    }

    #[test]
    fn online_network_allows_internet_only() {
        let net = online_network();
        assert_eq!(net.egress.unwrap().default, Some(NetworkAction::Allow));
        let ingress = net.ingress.unwrap();
        assert_eq!(ingress.default, Some(NetworkAction::Deny));
        assert_eq!(ingress.host_loopback, Some(NetworkAction::Deny));
    }

    #[test]
    fn host_isolation_opt_in_only_unblocks_processcontainer() {
        assert!(require_offline_isolation("processcontainer", true).is_ok());
        assert!(require_offline_isolation("processcontainer", false).is_err());
        for backend in ["bubblewrap", "seatbelt", "unknown"] {
            assert!(require_offline_isolation(backend, true).is_err());
        }
    }

    #[cfg(target_os = "windows")]
    #[test]
    fn native_token_and_synthetic_path_probe() {
        let Ok(path) = std::env::var("MINT_PSEC_SECURITY_PROBE") else {
            return;
        };
        let root = std::env::var("SystemRoot").unwrap();
        let mut req: Request = serde_json::from_value(serde_json::json!({
            "version": VERSION,
            "operation": "exec",
            "backend": "processcontainer",
            "path": path,
            "dir": std::path::Path::new(&path).parent().unwrap(),
            "readonly": [path],
            "env": {"SystemRoot": root, "LOCALAPPDATA": ""}
        }))
        .unwrap();
        let mut policy = compile(&req).unwrap();
        let deny_mode = std::env::var("MINT_PSEC_TEST_DENY_PIPE").ok();
        if let Some(mode) = deny_mode.as_deref() {
            let denied = match mode {
                "win32" => r"\\.\pipe\",
                "nt" => r"\Device\NamedPipe",
                _ => panic!("unsupported test mode"),
            }
            .to_string();
            req.denied.push(denied.clone());
            policy
                .filesystem
                .as_mut()
                .unwrap()
                .denied_paths
                .push(denied);
        }
        check(&req, &policy).unwrap();
        let mut process = match v1::spawn(policy, Default::default()) {
            Ok(process) => process,
            Err(error) if deny_mode.is_some() => {
                eprintln!("PSEC device deny rule rejected: {error}");
                return;
            }
            Err(error) => panic!("security probe failed to start: {error}"),
        };
        let deadline = Instant::now() + Duration::from_secs(45);
        while process.try_wait().unwrap().is_none() {
            if Instant::now() >= deadline {
                process.kill().unwrap();
                process.wait().unwrap();
                panic!("security probe timed out");
            }
            thread::sleep(Duration::from_millis(20));
        }
        let output = process.wait_with_output().unwrap();
        let text = String::from_utf8_lossy(&output.stdout);
        eprintln!("PSEC token and synthetic path probe: {text}");
        eprintln!(
            "PSEC probe stderr: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert!(matches!(output.outcome, WaitResult::Exited(0)));
        let result: serde_json::Value = serde_json::from_slice(&output.stdout).unwrap();
        for token in [&result, &result["child"]] {
            assert_eq!(token["app_container"], true);
            let caps = token["capabilities"].as_array().unwrap();
            for name in [
                "internetClient",
                "internetClientServer",
                "privateNetworkClientServer",
                "networkLoopback",
                "enterpriseAuthentication",
            ] {
                assert!(
                    !caps.contains(&token["named_sids"][name]),
                    "unexpected capability {name}"
                );
            }
            let reads = token["reads"].as_array().unwrap();
            assert_eq!(reads.len(), 3);
            assert_eq!(reads[0]["code"], 65);
            assert_eq!(reads[1]["code"], 65);
            assert_ne!(reads[2]["code"], 0);
        }
    }
    #[test]
    fn quoting_and_environment() {
        assert_eq!(posix_quote("a'b"), "'a'\\''b'");
        assert_eq!(windows_quote("a\\\"b\\"), "\"a\\\\\\\"b\\\\\"");
        assert!(forbidden_env("HTTPS_PROXY"));
        assert!(forbidden_env("GITHUB_TOKEN"));
        assert!(!forbidden_env("PATH"));
        assert!(wslc_env("GOCACHE"));
        assert!(!wslc_env("LD_PRELOAD"));
        assert!(!wslc_env("ENV"));
        assert!(check_wslc_dll_at(&std::env::current_exe().unwrap()).is_err());
        assert!(certified_wsl_version(
            "WSL version: 3.0.5.0\nKernel version: 6.18.58.1-1"
        ));
        assert!(!certified_wsl_version(
            "WSL version: 3.0.5.1\nKernel version: 6.18.58.1-1"
        ));
        assert!(!certified_wsl_version(
            "WSL version: 3.0.5.0\nKernel version: 6.18.58.2-1"
        ));
    }
    #[test]
    fn oversized_frame_is_rejected() {
        assert!(read_request(&[0x7f, 0, 0, 0][..]).is_err());
    }

    #[test]
    fn policy_is_offline_and_drains_beyond_the_limit() {
        let net = offline_network();
        assert_eq!(net.egress.unwrap().default, Some(NetworkAction::Deny));
        let ingress = net.ingress.unwrap();
        assert_eq!(ingress.default, Some(NetworkAction::Deny));
        assert_eq!(ingress.host_loopback, Some(NetworkAction::Deny));
        assert!(net.runtime_config.is_none());
        let data = vec![b'x'; MAX_OUTPUT + 100];
        let reader = capture(
            Box::new(Cursor::new(data)),
            Instant::now(),
            Arc::new(AtomicU64::new(1)),
        );
        let (output, truncated, error) = reader.join().unwrap();
        assert_eq!(output.len(), MAX_OUTPUT);
        assert!(truncated);
        assert!(error.is_none());
    }

    #[test]
    fn rejects_protocol_fields_and_forbidden_credentials() {
        let json = br#"{"version":"mint-mxc-v1","operation":"probe","backend":"processcontainer","extra":true}"#;
        let mut frame = (json.len() as u32).to_be_bytes().to_vec();
        frame.extend_from_slice(json);
        assert!(read_request(frame.as_slice()).is_err());
        assert!(forbidden_env("AWS_ACCESS_KEY_ID"));
        assert!(forbidden_env("https_proxy"));
    }

    #[cfg(feature = "wslc")]
    #[test]
    fn wslc_request_has_no_proxy_or_port_mappings() {
        let mut req: Request = serde_json::from_str(
            r#"{"version":"mint-mxc-v1","operation":"exec","backend":"wslc","path":"/bin/true","image":"staged","image_tar":"C:\\image.tar","storage_path":"C:\\store","cpus":2,"memory_mb":512}"#,
        )
        .unwrap();
        let dir = std::env::current_exe()
            .unwrap()
            .to_string_lossy()
            .to_string();
        req.image_tar = dir.clone();
        req.storage_path = dir;
        req.env
            .insert("PATH".into(), "/bin:/usr/bin:/usr/local/go/bin".into());
        let policy = compile(&req).unwrap();
        assert!(policy
            .command
            .starts_with("exec '/usr/local/libexec/mint-offline-init' "));
        assert!(policy.network.unwrap().runtime_config.is_none());
        match policy.containment {
            Containment::Wslc(wslc) => {
                assert!(wslc.port_mappings.is_empty());
                assert!(!wslc.gpu);
                assert_eq!(wslc.cpu_count, Some(2));
                assert_eq!(wslc.memory_mb, Some(512));
            }
            _ => panic!("unexpected backend"),
        }
        #[cfg(target_os = "windows")]
        {
            req.env.insert("PATH".into(), r"C:\Windows".into());
            assert!(compile(&req).is_err());
        }
        req.env.clear();
        req.env.insert("LD_PRELOAD".into(), "/tmp/inject".into());
        assert!(compile(&req).is_err());
    }
}
