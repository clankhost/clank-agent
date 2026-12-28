package backup

import "encoding/json"

const (
	// The MongoDB tools have no password environment variable, and a --password
	// flag would show up in the process list, so the password goes in a config file.
	writeMongoConfig = `(umask 077 && printf '%s\n' "$MONGO_TOOLS_CONFIG" > /tmp/mongo-tools.yaml)`
	mongoAuthFlags   = `--config /tmp/mongo-tools.yaml --authenticationDatabase admin --username=`
)

// mongoAuth returns the root user and the helper environment holding its
// password, or an empty user when the database was created without a login.
func mongoAuth(envVars map[string]string) (string, map[string]string) {
	user := envVars["MONGO_INITDB_ROOT_USERNAME"]
	password := envVars["MONGO_INITDB_ROOT_PASSWORD"]
	if user == "" || password == "" {
		return "", nil
	}
	// A JSON string is also a valid YAML string, so any password is quoted safely.
	quoted, err := json.Marshal(password)
	if err != nil {
		return "", nil
	}
	return user, map[string]string{"MONGO_TOOLS_CONFIG": "password: " + string(quoted)}
}
