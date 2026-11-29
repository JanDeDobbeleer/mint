use super::*;
use std::{
    fs,
    net::TcpListener,
    path::{Path, PathBuf},
    process::Command,
    time::{SystemTime, UNIX_EPOCH},
};

struct Scratch(PathBuf);

#[test]
fn opt_in_wslc_runtime_probe() {
    if std::env::var_os("MINT_WSLC_RUNTIME_PROBE").is_none() {
        return;
    }
    let available = v1::available_backends()
        .iter()
        .any(|backend| backend.backend == "wslc");
    eprintln!("WSLC SDK runtime available: {available}");
}

impl Drop for Scratch {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn guest(p: &Path) -> String {
    let p = p.to_str().unwrap().replace('\\', "/");
    let bytes = p.as_bytes();
    assert!(bytes.len() >= 3 && bytes[1] == b':' && bytes[2] == b'/');
    format!(
        "/mnt/{}{}",
        (bytes[0] as char).to_ascii_lowercase(),
        &p[2..]
    )
}

fn copy_tree(from: &Path, to: &Path) {
    let metadata = fs::symlink_metadata(from).unwrap();
    use std::os::windows::fs::MetadataExt;
    assert_eq!(metadata.file_attributes() & 0x400, 0, "reparse point");
    if metadata.is_dir() {
        fs::create_dir(to).unwrap();
        for entry in fs::read_dir(from).unwrap() {
            let entry = entry.unwrap();
            copy_tree(&entry.path(), &to.join(entry.file_name()));
        }
    } else {
        assert!(metadata.is_file(), "nonregular toolchain entry");
        fs::copy(from, to).unwrap();
    }
}

fn wait(mut process: v1::MxcProcess, limit: Duration) -> (WaitResult, Vec<u8>, Vec<u8>) {
    let started = Instant::now();
    let activity = Arc::new(AtomicU64::new(1));
    let stdout_closer = process.stdout_closer();
    let stderr_closer = process.stderr_closer();
    let stdout = process
        .take_stdout()
        .map(|s| capture(s, started, activity.clone()));
    let stderr = process.take_stderr().map(|s| capture(s, started, activity));
    let deadline = Instant::now() + limit;
    while process.try_wait().unwrap().is_none() {
        if Instant::now() >= deadline {
            process.kill().unwrap();
            process.wait().unwrap();
            panic!("WSLC probe timed out");
        }
        thread::sleep(Duration::from_millis(50));
    }
    let outcome = process.wait().unwrap();
    assert!(process.warnings().is_empty(), "WSLC cleanup warnings");
    drop(process);
    let deadline = Instant::now() + Duration::from_secs(3);
    while Instant::now() < deadline
        && (stdout.as_ref().is_some_and(|s| !s.is_finished())
            || stderr.as_ref().is_some_and(|s| !s.is_finished()))
    {
        thread::sleep(Duration::from_millis(20));
    }
    if stdout.as_ref().is_some_and(|s| !s.is_finished()) {
        stdout_closer.unwrap().close();
    }
    if stderr.as_ref().is_some_and(|s| !s.is_finished()) {
        stderr_closer.unwrap().close();
    }
    let drain = |stream: Option<Capture>| match stream {
        None => Vec::new(),
        Some(stream) => {
            let deadline = Instant::now() + Duration::from_secs(1);
            while !stream.is_finished() && Instant::now() < deadline {
                thread::sleep(Duration::from_millis(20));
            }
            assert!(stream.is_finished(), "probe output did not close");
            let (output, truncated, error) = stream.join().unwrap();
            assert!(!truncated && error.is_none(), "probe output unavailable");
            output
        }
    };
    (outcome, drain(stdout), drain(stderr))
}

fn launch(policy: ContainerRequest) -> v1::MxcProcess {
    let mut process = v1::spawn(policy, Default::default()).unwrap();
    let mut stdin = process.take_stdin().expect("WSLC stdin unavailable");
    stdin.write_all(&[0xa5]).unwrap();
    drop(stdin);
    process
}

#[test]
fn opt_in_wslc_offline_certification() {
    if std::env::var_os("MINT_WSLC_CERTIFY").is_none() {
        return;
    }
    let required = |key| std::env::var(key).unwrap_or_else(|_| panic!("missing {key}"));
    let image = required("MINT_WSLC_IMAGE_TAR");
    let host_go = required("MINT_GO_EXE");
    let linux_go = std::env::var("MINT_WSLC_GO_ROOT").ok();
    assert!(Path::new(&image).is_absolute());
    assert!(Path::new(&host_go).is_absolute());
    if let Some(ref path) = linux_go {
        assert!(Path::new(path).is_absolute());
    }
    let id = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let base = Path::new(env!("CARGO_MANIFEST_DIR")).join(format!("wslc-cert-{id}"));
    fs::create_dir(&base).unwrap();
    let scratch = Scratch(base);
    let work = scratch.0.join("work");
    let readonly = scratch.0.join("readonly");
    let secret = scratch.0.join("secret");
    let storage = scratch.0.join("storage");
    let tools = scratch.0.join("go");
    for path in [&work, &readonly, &secret, &storage] {
        fs::create_dir(path).unwrap();
    }
    fs::write(readonly.join("marker"), "readonly").unwrap();
    fs::write(secret.join("marker"), "ungranted").unwrap();
    for name in ["cache", "tmp", "modcache", "gopath"] {
        fs::create_dir(work.join(name)).unwrap();
    }
    if let Some(ref path) = linux_go {
        copy_tree(Path::new(path), &tools);
        assert!(
            tools.join("bin").join("go").is_file(),
            "missing Linux Go toolchain"
        );
    }
    let goroot = if linux_go.is_some() {
        guest(&tools)
    } else {
        "/usr/local/go".to_string()
    };
    let guest_probe = work.join("probe");
    let source = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("..")
        .join("..")
        .join("internal")
        .join("runtime")
        .join("mxc")
        .join("testdata")
        .join("wslcprobe")
        .join("main.go");
    let status = Command::new(&host_go)
        .env_clear()
        .env("SystemRoot", required("SystemRoot"))
        .env("GOENV", "off")
        .env("GOTOOLCHAIN", "local")
        .env("GOPROXY", "off")
        .env("GOSUMDB", "off")
        .env("GOOS", "linux")
        .env("GOARCH", "arm64")
        .env("CGO_ENABLED", "0")
        .env("GOCACHE", work.join("cache"))
        .env("GOTMPDIR", work.join("tmp"))
        .arg("build")
        .arg("-o")
        .arg(&guest_probe)
        .arg(source)
        .status()
        .unwrap();
    assert!(status.success(), "guest probe build failed");
    fs::write(work.join("go.mod"), "module mint.test/offline\n\ngo 1.21\n").unwrap();
    fs::write(
        work.join("smoke_test.go"),
        "package offline\nimport \"testing\"\nfunc TestOffline(t *testing.T) { if 2+2 != 4 { t.Fatal(\"bad math\") } }\n",
    )
    .unwrap();
    let listener4 = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener4.local_addr().unwrap().port();
    let listener6 = TcpListener::bind(format!("[::1]:{port}"))
        .expect("IPv6 host loopback listener is required for certification");
    let readonly_grants = if linux_go.is_some() {
        vec![readonly.clone(), tools.clone()]
    } else {
        vec![readonly.clone()]
    };
    let make = |path: &str, args: Vec<String>| -> Request {
        serde_json::from_value(serde_json::json!({
            "version": VERSION,
            "operation": "exec",
            "backend": "wslc",
            "image": format!("{WSLC_IMAGE_NAME}-{id:032x}"),
            "image_tar": image,
            "storage_path": storage,
            "path": path,
            "args": args,
            "dir": work,
            "readonly": readonly_grants,
            "readwrite": [work],
            "denied": [secret]
        }))
        .unwrap()
    };
    let req = make(
        &guest(&guest_probe),
        vec![
            guest(&work),
            guest(&readonly),
            guest(&secret.join("marker")),
            port.to_string(),
        ],
    );
    let policy = compile(&req).unwrap();
    check(&req, &policy).unwrap();
    let (exit, out, err) = wait(launch(policy), Duration::from_secs(90));
    assert!(
        matches!(exit, WaitResult::Exited(0)),
        "security probe failed: {} {}",
        String::from_utf8_lossy(&out),
        String::from_utf8_lossy(&err)
    );
    eprintln!(
        "WSLC security probe: {}{}",
        String::from_utf8_lossy(&out),
        String::from_utf8_lossy(&err)
    );
    assert_eq!(fs::read(work.join("written")).unwrap(), b"ok");
    assert!(!readonly.join("write").exists());
    listener4.set_nonblocking(true).unwrap();
    assert!(
        listener4.accept().is_err(),
        "IPv4 host loopback listener was contacted"
    );
    listener6.set_nonblocking(true).unwrap();
    assert!(
        listener6.accept().is_err(),
        "IPv6 host loopback listener was contacted"
    );

    let mut go_req = make(
        &format!("{goroot}/bin/go"),
        vec!["test".into(), "-mod=vendor".into(), "./...".into()],
    );
    go_req.env = [
        ("GOROOT", goroot),
        ("PATH", "/usr/local/go/bin:/usr/bin:/bin".into()),
        ("GOCACHE", guest(&work.join("cache"))),
        ("GOTMPDIR", guest(&work.join("tmp"))),
        ("TMPDIR", guest(&work.join("tmp"))),
        ("GOPATH", guest(&work.join("gopath"))),
        ("GOMODCACHE", guest(&work.join("modcache"))),
        ("GOTOOLCHAIN", "local".into()),
        ("GOSUMDB", "off".into()),
        ("GOENV", "off".into()),
        ("GOWORK", "off".into()),
        ("CGO_ENABLED", "0".into()),
    ]
    .into_iter()
    .map(|(k, v)| (k.into(), v))
    .collect();
    let (exit, out, err) = wait(launch(compile(&go_req).unwrap()), Duration::from_secs(180));
    assert!(
        matches!(exit, WaitResult::Exited(0)),
        "offline Go test failed: {} {}",
        String::from_utf8_lossy(&out),
        String::from_utf8_lossy(&err)
    );
    eprintln!("WSLC Go check: {}", String::from_utf8_lossy(&out));

    let heartbeat = work.join("heartbeat");
    let req = make(&guest(&guest_probe), vec!["hold".into(), guest(&heartbeat)]);
    let mut process = launch(compile(&req).unwrap());
    let deadline = Instant::now() + Duration::from_secs(30);
    while !heartbeat.exists() && Instant::now() < deadline {
        thread::sleep(Duration::from_millis(100));
    }
    if !heartbeat.exists() {
        process.kill().unwrap();
        process.wait().unwrap();
        assert!(process.warnings().is_empty(), "WSLC cancellation warnings");
        panic!("cancellation probe did not start its child");
    }
    process.kill().unwrap();
    process.wait().unwrap();
    drop(process);
    thread::sleep(Duration::from_secs(1));
    let before = fs::read(&heartbeat).unwrap();
    thread::sleep(Duration::from_secs(2));
    assert_eq!(
        before,
        fs::read(&heartbeat).unwrap(),
        "child survived boundary cancellation"
    );
    eprintln!("WSLC cancellation: child stopped with container");
    let req = make(
        "/bin/sh",
        vec!["-c".into(), "echo started > denied-start".into()],
    );
    let mut process = v1::spawn(compile(&req).unwrap(), Default::default()).unwrap();
    drop(process.take_stdin().expect("WSLC stdin unavailable"));
    let (exit, _, _) = wait(process, Duration::from_secs(30));
    assert!(matches!(exit, WaitResult::Exited(125)));
    assert!(
        !work.join("denied-start").exists(),
        "workload started after owner EOF"
    );
    eprintln!("WSLC start barrier: EOF prevented workload execution");
}
