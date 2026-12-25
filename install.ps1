#Requires -Version 5.1
#Requires -PSEdition Desktop
#Requires -RunAsAdministrator

[CmdletBinding(DefaultParameterSetName = 'Install')]
param(
    [Parameter(Mandatory, ParameterSetName = 'Install')]
    [ValidatePattern('\A[0-9]+\.[0-9]+\.[0-9]+\z')]
    [string]$Version,

    [Parameter(ParameterSetName = 'Install')]
    [string]$ReleaseDir = (Get-Location).Path,

    [Parameter(Mandatory, ParameterSetName = 'Remove')]
    [switch]$Remove
)

$ErrorActionPreference = 'Stop'
$taskName = 'pullgate'
$root = Join-Path ([Environment]::GetFolderPath('CommonApplicationData')) 'pullgate'
$installed = Join-Path $root 'pullgate.exe'
$repo = 'code6x/pullgate'

function Register-PullgateTask {
    param([string]$Executable, [string]$Directory, [string]$Name)
    # Always a new task, so nothing of an older one stays. The task cmdlets
    # come from a module, which does not see $ErrorActionPreference of this
    # script, so each one here has -ErrorAction Stop.
    $before = Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction SilentlyContinue
    if ($before) { Unregister-ScheduledTask -InputObject $before -Confirm:$false -ErrorAction Stop }
    $action = New-ScheduledTaskAction -Execute $Executable -Argument 'agent' -WorkingDirectory $Directory
    $trigger = New-ScheduledTaskTrigger -AtStartup
    $principal = New-ScheduledTaskPrincipal -UserId 'S-1-5-18' -LogonType ServiceAccount -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) `
        -RestartCount 10 -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable `
        -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    try {
        Register-ScheduledTask -TaskName $Name -TaskPath '\' -Action $action -Trigger $trigger `
            -Principal $principal -Settings $settings -ErrorAction Stop | Out-Null
    } catch {
        throw "The $Name task was not made, so pullgate does not start at boot: $_ Fix: run install.ps1 again."
    }
}

# Assert-PullgateTrustedFile stops unless only SYSTEM, Administrators and
# TrustedInstaller can change the file at Path, as pullgate checks its own
# files on Windows. They must own it and each folder above it. No other
# account may write, delete or take the file, or change its ACL. A folder
# above it may let others only read and run, except the root of the drive
# and ProgramData, where others may add new files of their own (as
# pullgate's own checks allow). A reparse point, and an access entry of a
# kind other than allow or deny, are refused.
function Assert-PullgateTrustedFile {
    param([string]$Path, [string]$Fix)
    $trusted = @('S-1-5-18', 'S-1-5-32-544', 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464')
    # The masks are decimal: Windows PowerShell reads a hex number over
    # 0x7FFFFFFF as a negative Int32.
    $all = [long]4294967295
    # Read, run, read the ACL, synchronize (0x1200A9), generic read and
    # execute (0xA0000000).
    $readOnly = [long]1179817 -bor [long]2684354560
    # Also add a file or a folder, write attributes, generic write
    # (0x40000116).
    $addOnly = $readOnly -bor [long]1073742102
    $addRoots = @([System.IO.Path]::GetPathRoot($Path), [Environment]::GetFolderPath('CommonApplicationData')) |
        ForEach-Object { $_.TrimEnd('\') }
    $sid = [System.Security.Principal.SecurityIdentifier]
    $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    if (-not $item -or $item.PSIsContainer) {
        throw "$Path is not a file. Fix: $Fix."
    }
    $current = $item.FullName
    while ($current) {
        $allowed = $readOnly
        if ($current -ne $item.FullName -and $addRoots -contains $current.TrimEnd('\')) { $allowed = $addOnly }
        $entry = Get-Item -LiteralPath $current -Force
        if ($entry.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
            throw "$current is a link or another reparse point. Fix: $Fix."
        }
        $acl = Get-Acl -LiteralPath $current
        foreach ($type in [regex]::Matches($acl.GetSecurityDescriptorSddlForm('Access'), '\(([A-Z]+);')) {
            if ($type.Groups[1].Value -cne 'A' -and $type.Groups[1].Value -cne 'D') {
                throw "$current has an access entry of a kind that the installer does not check. Fix: $Fix."
            }
        }
        if ($trusted -notcontains $acl.GetOwner($sid).Value) {
            throw "$current is not owned by SYSTEM or Administrators. Fix: $Fix."
        }
        foreach ($rule in $acl.GetAccessRules($true, $true, $sid)) {
            if ($rule.AccessControlType -ne 'Allow' -or $trusted -contains $rule.IdentityReference.Value) { continue }
            if ($rule.PropagationFlags -band [System.Security.AccessControl.PropagationFlags]::InheritOnly) { continue }
            $rights = ([long][int]$rule.FileSystemRights) -band $all
            if (($rights -band ($all -bxor $allowed)) -ne 0) {
                throw "Users other than SYSTEM and Administrators can change $current. Fix: $Fix."
            }
        }
        $parent = [System.IO.Path]::GetDirectoryName($current)
        if (-not $parent -or $parent -eq $current) { break }
        $current = $parent
    }
}

# Invoke-PullgateGh runs gh with only the environment it needs, and its
# home, profile and config in GhHome (a new folder in the protected
# stage): no token, no config and no cache of the operator's profile,
# which programs of the operator without elevation could change.
function Invoke-PullgateGh {
    param([string]$Gh, [string]$GhHome, [string[]]$Arguments)
    $info = New-Object System.Diagnostics.ProcessStartInfo
    $info.FileName = $Gh
    $info.Arguments = ($Arguments | ForEach-Object { '"' + $_ + '"' }) -join ' '
    $info.UseShellExecute = $false
    $info.RedirectStandardOutput = $true
    $info.EnvironmentVariables.Clear()
    $windows = [Environment]::GetFolderPath('Windows')
    $environment = @{
        SystemRoot = $windows; PATH = (Join-Path $windows 'System32'); HOME = $GhHome; USERPROFILE = $GhHome
        APPDATA = $GhHome; LOCALAPPDATA = $GhHome; TEMP = $GhHome; TMP = $GhHome; GH_CONFIG_DIR = $GhHome
        GH_NO_UPDATE_NOTIFIER = '1'; GH_NO_EXTENSION_UPDATE_NOTIFIER = '1'; GH_PROMPT_DISABLED = '1'
        GH_TELEMETRY = 'false'; NO_COLOR = '1'
    }
    foreach ($pair in $environment.GetEnumerator()) { $info.EnvironmentVariables[$pair.Key] = $pair.Value }
    $process = [System.Diagnostics.Process]::Start($info)
    $output = $process.StandardOutput.ReadToEnd()
    $process.WaitForExit()
    [pscustomobject]@{ ExitCode = $process.ExitCode; Output = $output }
}

# Assert-PullgateGh stops unless the GitHub CLI at Gh is 2.93.0 or newer
# (as install.sh needs) and only SYSTEM and Administrators can change it.
function Assert-PullgateGh {
    param([string]$Gh, [string]$GhHome)
    $fix = 'install GitHub CLI 2.93.0 or newer for all users in Program Files'
    if (-not (Test-Path -LiteralPath $Gh -PathType Leaf)) {
        throw "GitHub CLI is missing: $Gh. Fix: $fix."
    }
    Assert-PullgateTrustedFile -Path $Gh -Fix $fix
    $result = Invoke-PullgateGh -Gh $Gh -GhHome $GhHome -Arguments @('--version')
    $first = ($result.Output -split "`r?`n")[0]
    if ($result.ExitCode -ne 0 -or "$first" -notmatch '\Agh version ([0-9]+\.[0-9]+\.[0-9]+)( |\z)') {
        throw "$Gh prints no version that the installer can read. Fix: $fix."
    }
    $have = [version]$Matches[1]
    if ($have -lt [version]'2.93.0') {
        throw "$Gh is gh $have, older than 2.93.0. Fix: $fix."
    }
    Write-Output "GitHub CLI $have at $Gh checks the release."
}

# Confirm-PullgateRelease checks the build attestation of the archive. An
# installed pullgate.exe with verify-release checks it, with the policy
# built into it, so the old version checks the new one. A first install,
# or an installed version without verify-release, checks it with the
# GitHub CLI, after Assert-PullgateGh.
function Confirm-PullgateRelease {
    param([string]$Archive, [string]$Bundle, [string]$Sha256, [string]$Installed, [string]$Gh, [string]$GhHome, [string]$Repo)
    if (Test-Path -LiteralPath $Installed -PathType Leaf) {
        Assert-PullgateTrustedFile -Path $Installed -Fix "restore the ACL of $Installed, or remove the pullgate task and install again"
        $usage = (& $Installed help) -join "`n"
        if ($usage -match 'verify-release') {
            Write-Output "The installed $Installed checks the release (verify-release)."
            & $Installed verify-release --file $Archive --bundle $Bundle --sha256 $Sha256.ToLowerInvariant() --gh $Gh
            if ($LASTEXITCODE -ne 0) {
                throw 'The installed pullgate refused the release: its build attestation is not valid. Read the error above. Fix: download the archive, SHA256SUMS and the bundle again from the same release; do not use this release if it fails again.'
            }
            return
        }
        Write-Output "The installed $Installed cannot check a release, so GitHub CLI checks it."
    }
    Assert-PullgateGh -Gh $Gh -GhHome $GhHome
    $result = Invoke-PullgateGh -Gh $Gh -GhHome $GhHome -Arguments @('attestation', 'verify', $Archive, '--bundle', $Bundle,
        '--repo', $Repo, '--cert-identity', "https://github.com/$Repo/.github/workflows/release.yml@refs/heads/main",
        '--deny-self-hosted-runners')
    Write-Output $result.Output
    if ($result.ExitCode -ne 0) {
        throw 'The release attestation failed. Download the archive and bundle from the same release.'
    }
}

# New-PullgateFolder makes a folder with the security descriptor Sddl,
# set when the folder is made, so there is no moment when others can
# change it.
function New-PullgateFolder {
    param([string]$Path, [string]$Sddl)
    $security = New-Object System.Security.AccessControl.DirectorySecurity
    $security.SetSecurityDescriptorSddlForm($Sddl)
    [void][System.IO.Directory]::CreateDirectory($Path, $security)
}

# Initialize-PullgateRoot makes the protected folder of pullgate when it
# is missing, as pullgate init makes it, and checks it: owned by SYSTEM or
# Administrators, with access for those two only, and not a reparse point.
function Initialize-PullgateRoot {
    param([string]$Root)
    if (-not (Test-Path -LiteralPath $Root)) {
        New-PullgateFolder -Path $Root -Sddl 'O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)'
    }
    $fix = "remove $Root, or restore its owner (Administrators) and its ACL (SYSTEM and Administrators only)"
    $entry = Get-Item -LiteralPath $Root -Force
    if (-not $entry.PSIsContainer -or ($entry.Attributes -band [System.IO.FileAttributes]::ReparsePoint)) {
        throw "$Root is not a plain folder. Fix: $fix."
    }
    $sid = [System.Security.Principal.SecurityIdentifier]
    $acl = Get-Acl -LiteralPath $Root
    $privileged = @('S-1-5-18', 'S-1-5-32-544')
    if ($privileged -notcontains $acl.GetOwner($sid).Value) { throw "$Root is not owned by SYSTEM or Administrators. Fix: $fix." }
    foreach ($type in [regex]::Matches($acl.GetSecurityDescriptorSddlForm('Access'), '\(([A-Z]+);')) {
        if ($type.Groups[1].Value -cne 'A') { throw "$Root has an access entry that is not an allow entry. Fix: $fix." }
    }
    foreach ($rule in $acl.GetAccessRules($true, $true, $sid)) {
        if ($privileged -notcontains $rule.IdentityReference.Value) { throw "Others than SYSTEM and Administrators have access to $Root. Fix: $fix." }
    }
}

# Stop-OneTask ends a task and waits until it does not run.
function Stop-OneTask {
    param([string]$Name)
    $task = Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction SilentlyContinue
    if ($task -and $task.State -eq 'Running') {
        Stop-ScheduledTask -InputObject $task -ErrorAction SilentlyContinue # the loop below decides
        for ($i = 0; $i -lt 30; $i++) {
            $current = Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction SilentlyContinue
            if (-not $current -or $current.State -ne 'Running') { return }
            Start-Sleep -Milliseconds 200
        }
        throw "The $Name task did not stop. Stop it in Task Scheduler and retry."
    }
}

# Stop-PullgateTask ends the agent. It first ends and removes the update
# task of /update, which would put another version in place or start the
# agent again. The agent can make that task until it is stopped, so it
# looks again after it. It returns $true when there was an update task.
function Stop-PullgateTask {
    $found = $false
    for ($try = 0; $try -lt 5; $try++) {
        Stop-OneTask -Name 'pullgate-update'
        $update = Get-ScheduledTask -TaskName 'pullgate-update' -TaskPath '\' -ErrorAction SilentlyContinue
        if ($update) {
            $found = $true
            # It can be gone already: it removes itself. The check below decides.
            Unregister-ScheduledTask -InputObject $update -Confirm:$false -ErrorAction SilentlyContinue
        }
        Stop-OneTask -Name $taskName
        if (-not (Get-ScheduledTask -TaskName 'pullgate-update' -TaskPath '\' -ErrorAction SilentlyContinue)) { return $found }
    }
    throw 'An update of pullgate runs. Wait for its message, then retry.'
}

if ($Remove) {
    [void](Stop-PullgateTask)
    $task = Get-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction SilentlyContinue
    if ($task) {
        Unregister-ScheduledTask -InputObject $task -Confirm:$false -ErrorAction Stop
    }
    # Leave the protected directory for recovery and audit. The agent and
    # its automatic startup are gone as soon as the task is unregistered.
    Write-Output "Removed the pullgate task. The files are still in $root."
    return
}

$archiveName = "pullgate_${Version}_windows_amd64.tar.gz"
# Stage the files in the protected folder of pullgate, in a new folder
# that only SYSTEM and Administrators can change. Not in the operator's
# profile: programs of the same user that run without elevation could
# swap a checked file there before it is used. The OWNER RIGHTS entry
# keeps an owner that is not SYSTEM or Administrators from changing the
# ACL of a staged file.
Initialize-PullgateRoot -Root $root
$stage = Join-Path $root ("stage-" + [Guid]::NewGuid().ToString('N'))
New-PullgateFolder -Path $stage -Sddl 'O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICIIO;0x1200a9;;;OW)'
try {
    foreach ($name in @($archiveName, 'SHA256SUMS', "pullgate_${Version}.sigstore.json")) {
        Copy-Item -LiteralPath (Join-Path $ReleaseDir $name) -Destination $stage
    }
    $archive = Join-Path $stage $archiveName
    $checksums = Join-Path $stage 'SHA256SUMS'
    $bundle = Join-Path $stage "pullgate_${Version}.sigstore.json"
    $pattern = '\A([0-9a-fA-F]{64})  ' + [regex]::Escape($archiveName) + '\z'
    $hashes = @(Get-Content -LiteralPath $checksums | ForEach-Object {
        if ($_ -cmatch $pattern) { $Matches[1] }
    })
    if ($hashes.Count -ne 1 -or (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash -ne $hashes[0]) {
        throw 'The Windows archive failed its SHA-256 check. Download all three files from the same release.'
    }

    $gh = Join-Path ([Environment]::GetFolderPath('ProgramFiles')) 'GitHub CLI\gh.exe'
    $ghHome = Join-Path $stage 'gh-home'
    New-Item -Path $ghHome -ItemType Directory | Out-Null
    Confirm-PullgateRelease -Archive $archive -Bundle $bundle -Sha256 $hashes[0] -Installed $installed -Gh $gh -GhHome $ghHome -Repo $repo

    $tar = Join-Path ([Environment]::SystemDirectory) 'tar.exe'
    & $tar -xf $archive -C $stage 'pullgate.exe'
    if ($LASTEXITCODE -ne 0) { throw 'Could not extract the verified Windows archive. Download it again.' }
    $binary = Join-Path $stage 'pullgate.exe'
    $reported = & $binary version
    if ($LASTEXITCODE -ne 0 -or $reported -cne "pullgate $Version") {
        throw 'The binary version does not match the requested release. Fix: download and verify the archive of that version again, then run install.ps1 from it.'
    }
    $old = Get-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction SilentlyContinue
    # An update task may have stopped the agent for a moment: then the agent
    # must start again here.
    $updating = Stop-PullgateTask
    & $binary install-binary
    if ($LASTEXITCODE -ne 0) {
        # The agent that ran before must not stay stopped.
        if ($old -and $old.State -ne 'Disabled' -and ($old.State -eq 'Running' -or $updating)) {
            Start-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction SilentlyContinue
        }
        throw 'The protected binary did not install. Read the pullgate error above and retry.'
    }

    Register-PullgateTask -Executable $installed -Directory $root -Name $taskName

    if (-not $old -or $old.State -eq 'Disabled') {
        Disable-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction Stop | Out-Null
        Write-Output "Installed pullgate. Run setup and doctor, then enable and start the task."
    } elseif ($old.State -eq 'Running' -or $updating) {
        Start-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction Stop
    } else {
        Write-Output "Installed pullgate. The pullgate task did not run before, so it is not started. To start it: Start-ScheduledTask -TaskName pullgate"
    }
} finally {
    Remove-Item -LiteralPath $stage -Recurse -Force
}
