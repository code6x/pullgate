#Requires -Version 5.1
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
    $action = New-ScheduledTaskAction -Execute $Executable -Argument 'agent' -WorkingDirectory $Directory
    $trigger = New-ScheduledTaskTrigger -AtStartup
    $principal = New-ScheduledTaskPrincipal -UserId 'S-1-5-18' -LogonType ServiceAccount -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) `
        -RestartCount 10 -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable `
        -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    Register-ScheduledTask -TaskName $Name -TaskPath '\' -Action $action -Trigger $trigger `
        -Principal $principal -Settings $settings -Force | Out-Null
}

# Assert-PullgateTrustedFile stops unless only SYSTEM, Administrators and
# TrustedInstaller can change the file at Path, as pullgate checks its own
# files on Windows. They must own it and each folder above it. No other
# account may write, delete or take the file, or change its ACL. A folder
# above it may let others add new files (as C:\ and ProgramData do), but
# not delete or replace what is in it. A reparse point is refused.
function Assert-PullgateTrustedFile {
    param([string]$Path, [string]$Fix)
    $trusted = @('S-1-5-18', 'S-1-5-32-544', 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464')
    # Write data, append, write attributes, delete, delete a child, change
    # the ACL or the owner, generic all or write.
    $fileWrite = 0x500D0156
    # In a folder: delete, delete a child, change the ACL or the owner,
    # generic all.
    $folderWrite = 0x100D0040
    $sid = [System.Security.Principal.SecurityIdentifier]
    $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
    if (-not $item -or $item.PSIsContainer) {
        throw "$Path is not a file. Fix: $Fix."
    }
    $current = $item.FullName
    $mask = $fileWrite
    while ($current) {
        $entry = Get-Item -LiteralPath $current -Force
        if ($entry.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
            throw "$current is a link or another reparse point. Fix: $Fix."
        }
        $acl = Get-Acl -LiteralPath $current
        if ($trusted -notcontains $acl.GetOwner($sid).Value) {
            throw "$current is not owned by SYSTEM or Administrators. Fix: $Fix."
        }
        foreach ($rule in $acl.GetAccessRules($true, $true, $sid)) {
            if ($rule.AccessControlType -ne 'Allow' -or $trusted -contains $rule.IdentityReference.Value) { continue }
            if ($rule.PropagationFlags -band [System.Security.AccessControl.PropagationFlags]::InheritOnly) { continue }
            if ([long]$rule.FileSystemRights -band $mask) {
                throw "Users other than SYSTEM and Administrators can change $current. Fix: $Fix."
            }
        }
        $parent = [System.IO.Path]::GetDirectoryName($current)
        if (-not $parent -or $parent -eq $current) { break }
        $current = $parent
        $mask = $folderWrite
    }
}

# Assert-PullgateGh stops unless the GitHub CLI at Gh is 2.93.0 or newer
# (as install.sh needs) and only SYSTEM and Administrators can change it.
function Assert-PullgateGh {
    param([string]$Gh)
    $fix = 'install GitHub CLI 2.93.0 or newer for all users in Program Files'
    if (-not (Test-Path -LiteralPath $Gh -PathType Leaf)) {
        throw "GitHub CLI is missing: $Gh. Fix: $fix."
    }
    Assert-PullgateTrustedFile -Path $Gh -Fix $fix
    $first = @(& $Gh --version)[0]
    if ($LASTEXITCODE -ne 0 -or "$first" -notmatch '\Agh version ([0-9]+\.[0-9]+\.[0-9]+)( |\z)') {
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
    param([string]$Archive, [string]$Bundle, [string]$Sha256, [string]$Installed, [string]$Gh, [string]$Repo)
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
    Assert-PullgateGh -Gh $Gh
    & $Gh attestation verify $Archive --bundle $Bundle --repo $Repo `
        --cert-identity "https://github.com/$Repo/.github/workflows/release.yml@refs/heads/main" `
        --deny-self-hosted-runners
    if ($LASTEXITCODE -ne 0) {
        throw 'The release attestation failed. Download the archive and bundle from the same release.'
    }
}

function Stop-PullgateTask {
    $task = Get-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction SilentlyContinue
    if ($task -and $task.State -eq 'Running') {
        Stop-ScheduledTask -InputObject $task
        for ($i = 0; $i -lt 30; $i++) {
            $current = Get-ScheduledTask -TaskName $taskName -TaskPath '\'
            if ($current.State -ne 'Running') { return }
            Start-Sleep -Milliseconds 200
        }
        throw 'The pullgate task did not stop. Stop it in Task Scheduler and retry.'
    }
}

if ($Remove) {
    Stop-PullgateTask
    $task = Get-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction SilentlyContinue
    if ($task) {
        Unregister-ScheduledTask -InputObject $task -Confirm:$false
    }
    # Leave the protected directory for recovery and audit. The agent and
    # its automatic startup are gone as soon as the task is unregistered.
    Write-Output "Removed the pullgate task. The files are still in $root."
    return
}

$archiveName = "pullgate_${Version}_windows_amd64.tar.gz"
# Use the elevated operator's private profile for the staging directory.
$stage = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) ("pullgate-" + [Guid]::NewGuid().ToString('N'))
New-Item -Path $stage -ItemType Directory | Out-Null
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
    Confirm-PullgateRelease -Archive $archive -Bundle $bundle -Sha256 $hashes[0] -Installed $installed -Gh $gh -Repo $repo

    $tar = Join-Path ([Environment]::SystemDirectory) 'tar.exe'
    & $tar -xf $archive -C $stage 'pullgate.exe'
    if ($LASTEXITCODE -ne 0) { throw 'Could not extract the verified Windows archive. Download it again.' }
    $binary = Join-Path $stage 'pullgate.exe'
    $reported = & $binary version
    if ($LASTEXITCODE -ne 0 -or $reported -cne "pullgate $Version") {
        throw 'The binary version does not match the requested release. Fix: download and verify the archive of that version again, then run install.ps1 from it.'
    }
    $old = Get-ScheduledTask -TaskName $taskName -TaskPath '\' -ErrorAction SilentlyContinue
    Stop-PullgateTask
    & $binary install-binary
    if ($LASTEXITCODE -ne 0) { throw 'The protected binary did not install. Read the pullgate error above and retry.' }

    Register-PullgateTask -Executable $installed -Directory $root -Name $taskName

    if (-not $old -or $old.State -eq 'Disabled') {
        Disable-ScheduledTask -TaskName $taskName -TaskPath '\' | Out-Null
        Write-Output "Installed pullgate. Run setup and doctor, then enable and start the task."
    } elseif ($old.State -eq 'Running') {
        Start-ScheduledTask -TaskName $taskName -TaskPath '\'
    }
} finally {
    Remove-Item -LiteralPath $stage -Recurse -Force
}
