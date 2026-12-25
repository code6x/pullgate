# Example check script. It runs before the question, for each new commit,
# without the rights of an administrator. The files of the commit are in
# $Env:PULLGATE_TREE (read only). Treat them as data: never run them here.
#   exit 0: ask the owner
#   exit 3: this commit changes nothing on this PC; do not ask
#   other:  do not ask; the owner gets the output
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false

# Every .json file of the commit must be valid.
$bad = 0
foreach ($file in Get-ChildItem -LiteralPath $Env:PULLGATE_TREE -Recurse -File -Filter '*.json') {
    try {
        [void]([IO.File]::ReadAllText($file.FullName) | ConvertFrom-Json)
    } catch {
        Write-Output "$($file.FullName): not valid JSON"
        $bad++
    }
}
if ($bad) { exit 1 }
exit 0
