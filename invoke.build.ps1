$SourceFiles = (Get-ChildItem internal/*/*.go, internal/*/*/*.go, pkg/*/*.go)
$ClusterdCmdFiles = (Get-ChildItem cmd/clusterd/*.go)
$ClusterdCtlCmdFiles = (Get-ChildItem cmd/clusterdctl/*.go)

$ClusterdSourceFiles = @($ClusterdCmdFiles) + $SourceFiles
$ClusterdCtlSourceFiles = @($ClusterdCtlCmdFiles) + $SourceFiles


function Build-WithGo {
    param (
        [string] $goos,
        [string] $outputFile,
        [string] $inputs
    )

    $oldCGO = $env:CGO
    $oldGOOS = $nv:GOOS

    try {
        $env:CGO = "0"
        $env:GOOS = "windows"
        exec {
            go build -o $($outputFile) $($inputs)
        }
    }
    finally {
        $env:GOOS = $oldGOOS
        $env:CGO = $oldCGO
    }
}

task windows-clusterd -Outputs out/clusterd.exe -Inputs $ClusterdSourceFiles {
    Build-WithGo -goos "windows" -outputFile $Outputs -inputs ./cmd/clusterd
}

task windows-clusterdctl -Outputs out/clusterdctl.exe -Inputs $ClusterdCtlSourceFiles {
    Build-WithGo -goos "windows" -outputFile $Outputs -inputs ./cmd/clusterdctl
}

task linux-clusterd -Outputs out/clusterd.exe -Inputs $ClusterdSourceFiles {
    Build-WithGo -goos "linux" -outputFile $Outputs -inputs ./cmd/clusterd
}

task linux-clusterdctl -Outputs out/clusterdctl.exe -Inputs $ClusterdCtlSourceFiles {
    Build-WithGo -goos "linux" -outputFile $Outputs -inputs ./cmd/clusterdctl
}

task windows-all windows-clusterd, windows-clusterdctl, {

}

task linux-all linux-clusterd, linux-clusterdctl, {

}

task clean-out {
    Remove-Item -Recurse -ErrorAction Continue ./out
}

task . windows-all, {

}