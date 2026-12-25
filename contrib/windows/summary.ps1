# Example summary script. Its output is in the question, so the owner sees
# it before the tap. It runs without the rights of an administrator, as
# check.ps1. Print the most important lines first; a line that starts with
# "WARN: " stands at the top of the question.
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false

# The changed paths, each ended by a NUL byte.
$changed = @([IO.File]::ReadAllText($Env:PULLGATE_CHANGED_FILES).Split([char]0) | Where-Object { $_ })
$scripts = @($changed | Where-Object { $_ -like '*.ps1' })
if ($scripts.Count) { Write-Output "WARN: $($scripts.Count) PowerShell scripts change" }
Write-Output "$($changed.Count) files change"
exit 0
