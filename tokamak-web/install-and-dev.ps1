$env:Path = "C:\Program Files\nodejs;" + $env:Path
Set-Location "C:\Working\Acme\tokamak\apps\web"
npm install
npm run dev
