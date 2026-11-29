use crate::Request;
use std::path::Path;

fn reject_remote_syntax(value: &str) -> Result<(), String> {
    let value = value.replace('/', "\\").to_ascii_lowercase();
    if value.contains("\\\\")
        || value.contains("\\??\\")
        || value.contains("\\device\\")
        || value.contains("\\global??\\")
        || value.contains("\\dosdevices\\")
        || value.contains("\\globalroot\\")
    {
        return Err("UNC and device paths are unsupported".into());
    }
    Ok(())
}

#[cfg(any(target_os = "windows", test))]
fn drive_references(
    value: &str,
    mut check: impl FnMut(&str) -> Result<(), String>,
) -> Result<(), String> {
    let bytes = value.as_bytes();
    let mut i = 0;
    while i + 1 < bytes.len() {
        if bytes[i].is_ascii_alphabetic() && bytes[i + 1] == b':' {
            if i + 2 >= bytes.len() || !matches!(bytes[i + 2], b'\\' | b'/') {
                return Err("drive-relative path is unsupported".into());
            }
            let mut end = i + 3;
            while end < bytes.len() && !b";=,\t".contains(&bytes[end]) {
                end += 1;
            }
            // Delimiters and drive markers are ASCII and therefore UTF-8 boundaries.
            check(&value[i..end])?;
            i = end;
        } else {
            i += 1;
        }
    }
    Ok(())
}

pub fn validate(req: &Request) -> Result<(), String> {
    for p in req.readonly.iter().chain(&req.readwrite) {
        check_path(p, true)?;
        if req.backend == "wslc"
            && !std::fs::metadata(p)
                .map_err(|_| "cannot inspect grant")?
                .is_dir()
        {
            return Err("WSLC filesystem grants must be directories".into());
        }
    }
    for p in &req.denied {
        check_path(p, false)?;
    }
    for p in [&req.image_tar, &req.storage_path] {
        if !p.is_empty() {
            check_path(p, p == &req.storage_path)?;
        }
    }
    if !req.path.is_empty() {
        reject_remote_syntax(&req.path)?;
        if req.backend == "wslc" {
            guest_path(&req.path)?;
        } else {
            check_path(&req.path, false)?;
        }
    }
    if !req.dir.is_empty() {
        check_path(&req.dir, false)?;
    }
    if req.backend == "wslc" && !req.dir.is_empty() {
        let dir = std::fs::canonicalize(&req.dir).map_err(|_| "invalid WSLC working directory")?;
        if !dir.is_dir() {
            return Err("WSLC working directory must be a directory".into());
        }
        let covered = req
            .readonly
            .iter()
            .chain(&req.readwrite)
            .filter_map(|p| std::fs::canonicalize(p).ok())
            .any(|grant| within(&grant, &dir));
        if !covered {
            return Err("WSLC working directory must be covered by a filesystem grant".into());
        }
    }
    for value in req.env.values() {
        reject_remote_syntax(value)?;
        #[cfg(target_os = "windows")]
        {
            if req.backend == "wslc" {
                let bytes = value.as_bytes();
                for i in 0..bytes.len().saturating_sub(2) {
                    if (i == 0 || b";=, \t".contains(&bytes[i - 1]))
                        && bytes[i].is_ascii_alphabetic()
                        && bytes[i + 1] == b':'
                        && matches!(bytes[i + 2], b'\\' | b'/')
                    {
                        return Err("Windows paths are unsupported in WSLC environment".into());
                    }
                }
                for p in value.split([':', ';', '=', ',', ' ', '\t']) {
                    guest_path(p)?;
                }
            } else {
                drive_references(value, |p| check_path(p, false))?;
            }
        }
        #[cfg(not(target_os = "windows"))]
        if req.backend != "wslc" {
            for part in value.split([':', ';', '=', ',', '\t']) {
                for p in std::iter::once(part).chain(part.split_whitespace()) {
                    if Path::new(p).is_absolute() {
                        check_path(p, false)?;
                    }
                }
            }
        }
    }
    Ok(())
}

fn within(parent: &Path, child: &Path) -> bool {
    #[cfg(target_os = "windows")]
    {
        let parent = parent.to_string_lossy().to_lowercase();
        let child = child.to_string_lossy().to_lowercase();
        child == parent
            || child
                .strip_prefix(&parent)
                .is_some_and(|suffix| suffix.starts_with('\\'))
    }
    #[cfg(not(target_os = "windows"))]
    child.starts_with(parent)
}

#[cfg(target_os = "windows")]
fn guest_path(p: &str) -> Result<(), String> {
    // Refuse ambiguous traversal rather than guessing how the guest resolves it.
    let parts: Vec<_> = p.split('/').collect();
    if parts.contains(&"..") || parts.contains(&".") {
        return Err("guest path traversal is unsupported".into());
    }
    if parts.len() >= 3 && parts[0].is_empty() && parts[1] == "mnt" {
        let drive = parts[2].as_bytes();
        if drive.len() == 1 && drive[0].is_ascii_alphabetic() {
            return platform_check(&format!("{}:\\", drive[0] as char), false);
        }
    }
    Ok(())
}

#[cfg(not(target_os = "windows"))]
fn guest_path(_p: &str) -> Result<(), String> {
    Ok(())
}

fn check_path(p: &str, descendants: bool) -> Result<(), String> {
    reject_remote_syntax(p)?;
    platform_check(p, descendants)?;
    let mut candidate = Path::new(p);
    loop {
        match std::fs::canonicalize(candidate) {
            Ok(resolved) => {
                let resolved = resolved.to_str().ok_or("invalid path encoding")?;
                #[cfg(target_os = "windows")]
                let resolved = resolved.strip_prefix(r"\\?\").unwrap_or(resolved);
                platform_check(resolved, descendants)?;
                return Ok(());
            }
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                candidate = candidate.parent().ok_or("cannot resolve path")?;
            }
            Err(_) => return Err("cannot resolve path".into()),
        }
    }
}

#[cfg(target_os = "windows")]
fn platform_check(p: &str, descendants: bool) -> Result<(), String> {
    use std::os::windows::{ffi::OsStrExt, fs::MetadataExt};
    #[link(name = "kernel32")]
    extern "system" {
        fn GetDriveTypeW(root: *const u16) -> u32;
    }
    let bytes = p.as_bytes();
    if bytes.len() < 3
        || !bytes[0].is_ascii_alphabetic()
        || bytes[1] != b':'
        || !matches!(bytes[2], b'\\' | b'/')
    {
        return Err("path must use a local drive".into());
    }
    for component in p[3..].split(['\\', '/']) {
        if component.contains(':') {
            return Err("device and alternate stream paths are unsupported".into());
        }
        let name = component
            .split('.')
            .next()
            .unwrap_or("")
            .trim_end()
            .to_ascii_uppercase();
        let device = matches!(
            name.as_str(),
            "CON" | "PRN" | "AUX" | "NUL" | "CONIN$" | "CONOUT$"
        ) || (name.len() == 4
            && (name.starts_with("COM") || name.starts_with("LPT"))
            && (b'1'..=b'9').contains(&name.as_bytes()[3]));
        if device {
            return Err("device paths are unsupported".into());
        }
    }
    let root = format!("{}:\\", bytes[0] as char);
    let wide: Vec<u16> = std::ffi::OsStr::new(&root)
        .encode_wide()
        .chain([0])
        .collect();
    match unsafe { GetDriveTypeW(wide.as_ptr()) } {
        2 | 3 | 5 | 6 => {}
        _ => return Err("drive is remote or unavailable".into()),
    }
    if descendants {
        let mut pending = vec![std::path::PathBuf::from(p)];
        while let Some(path) = pending.pop() {
            let info =
                std::fs::symlink_metadata(&path).map_err(|_| "cannot inspect filesystem tree")?;
            if info.file_attributes() & 0x400 != 0 {
                return Err("filesystem tree contains a reparse point".into());
            }
            if info.is_dir() {
                for entry in
                    std::fs::read_dir(path).map_err(|_| "cannot inspect filesystem tree")?
                {
                    pending.push(entry.map_err(|_| "cannot inspect filesystem tree")?.path());
                }
            }
        }
    }
    Ok(())
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn network_filesystem(kind: &str) -> bool {
    let kind = kind.to_ascii_lowercase();
    [
        "fuse", "nfs", "smb", "cifs", "davfs", "9p", "ceph", "gluster", "afs", "lustre", "coda",
        "sshfs",
    ]
    .iter()
    .any(|prefix| kind.starts_with(prefix))
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn overlaps(mount: &str, target: &str, descendants: bool) -> bool {
    let mount = Path::new(mount);
    let target = Path::new(target);
    target.starts_with(mount) || (descendants && mount.starts_with(target))
}

#[cfg(target_os = "linux")]
fn platform_check(p: &str, descendants: bool) -> Result<(), String> {
    if !Path::new(p).is_absolute() {
        return Err("path must be absolute".into());
    }
    let table = std::fs::read_to_string("/proc/self/mountinfo")
        .map_err(|_| "cannot inspect mounted filesystems")?;
    for line in table.lines() {
        let (left, right) = line.split_once(" - ").ok_or("invalid mount table")?;
        let mount = left
            .split_whitespace()
            .nth(4)
            .ok_or("invalid mount table")?;
        let kind = right
            .split_whitespace()
            .next()
            .ok_or("invalid mount table")?;
        let mount = mount
            .replace("\\040", " ")
            .replace("\\011", "\t")
            .replace("\\012", "\n")
            .replace("\\134", "\\");
        if network_filesystem(kind) && overlaps(&mount, p, descendants) {
            return Err("path overlaps a network-backed filesystem".into());
        }
    }
    Ok(())
}

#[cfg(target_os = "macos")]
fn platform_check(p: &str, descendants: bool) -> Result<(), String> {
    use std::ffi::CStr;
    if !Path::new(p).is_absolute() {
        return Err("path must be absolute".into());
    }
    let count = unsafe { libc::getfsstat(std::ptr::null_mut(), 0, libc::MNT_NOWAIT) };
    if count <= 0 {
        return Err("cannot inspect mounted filesystems".into());
    }
    let mut mounts = vec![unsafe { std::mem::zeroed::<libc::statfs>() }; count as usize + 16];
    let bytes = mounts.len() * std::mem::size_of::<libc::statfs>();
    let count = unsafe { libc::getfsstat(mounts.as_mut_ptr(), bytes as i32, libc::MNT_NOWAIT) };
    if count < 0 || count as usize > mounts.len() {
        return Err("cannot inspect mounted filesystems".into());
    }
    for mount in mounts.iter().take(count as usize) {
        let name = unsafe { CStr::from_ptr(mount.f_mntonname.as_ptr()) }.to_string_lossy();
        let kind = unsafe { CStr::from_ptr(mount.f_fstypename.as_ptr()) }.to_string_lossy();
        if (mount.f_flags & libc::MNT_LOCAL as u32 == 0 || network_filesystem(&kind))
            && overlaps(&name, p, descendants)
        {
            return Err("path overlaps a network-backed filesystem".into());
        }
    }
    Ok(())
}

#[cfg(not(any(target_os = "windows", target_os = "linux", target_os = "macos")))]
fn platform_check(_p: &str, _descendants: bool) -> Result<(), String> {
    Err("filesystem locality cannot be verified on this platform".into())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn remote_syntax_and_drive_lists() {
        for path in [
            r"\\server\share",
            r"\\?\C:\file",
            r"\??\C:\file",
            "//server/share",
        ] {
            assert!(reject_remote_syntax(path).is_err());
        }
        let mut drives = Vec::new();
        drive_references(r"C:\bin;Z:\cache", |p| {
            drives.push(p.to_string());
            Ok(())
        })
        .unwrap();
        assert_eq!(drives, [r"C:\bin", r"Z:\cache"]);
        assert!(drive_references(r"C:\bin;Z:\cache", |p| {
            if p.starts_with("Z:") {
                Err("remote".into())
            } else {
                Ok(())
            }
        })
        .is_err());
        assert!(drive_references(r"Z:relative", |_| Ok(())).is_err());
    }

    #[test]
    fn request_rejects_remote_paths_before_execution() {
        let mut req: Request = serde_json::from_str(
            r#"{"version":"mint-mxc-v1","operation":"exec","backend":"wslc","path":"/bin/true"}"#,
        )
        .unwrap();
        req.readonly.push(r"\\server\share".into());
        assert!(validate(&req).is_err());
        req.readonly.clear();
        req.path = r"\\server\program.exe".into();
        assert!(validate(&req).is_err());
        req.path = "/bin/true".into();
        req.env.insert("PATH".into(), r"\\server\share".into());
        assert!(validate(&req).is_err());
    }
}
