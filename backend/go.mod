module spotify-shuffler

go 1.24.0

require (
	golang.org/x/oauth2 v0.35.0
	spotify-shuffler/frontend v0.0.0
)

replace spotify-shuffler/frontend => ../frontend
