#!/bin/bash
set -euo pipefail

# Start PostgreSQL service
service postgresql start

# Wait for PostgreSQL to fully start
for i in {1..30}; do
    if pg_isready -h localhost; then
        break
    fi
    echo "Waiting for PostgreSQL to start... ($i/30)"
    sleep 1
done

# Create the databases and user idempotently
for db in quackfs quackfs_test; do
    if ! sudo -u postgres psql -tAc "SELECT 1 FROM pg_database WHERE datname = '$db'" | grep -q 1; then
        sudo -u postgres psql -c "CREATE DATABASE $db;"
    fi
    sudo -u postgres psql -c "GRANT ALL PRIVILEGES ON DATABASE $db TO postgres;"
done

# Use SCRAM-SHA-256 for stored password hashes and new password changes.
# Blood's pg client rejects MD5 authentication.
sudo -u postgres psql -c "ALTER SYSTEM SET password_encryption = 'scram-sha-256';"
sudo -u postgres psql -c "SET password_encryption = 'scram-sha-256'; ALTER USER postgres WITH PASSWORD 'password';"

# Configure PostgreSQL to allow SCRAM-SHA-256 password-based authentication.
sudo sed -i '/^host/s/ident/scram-sha-256/; /^host/s/md5/scram-sha-256/' /etc/postgresql/12/main/pg_hba.conf
sudo sed -i '/^local/s/peer/trust/' /etc/postgresql/12/main/pg_hba.conf
if ! sudo grep -q '^host all all 0.0.0.0/0 scram-sha-256' /etc/postgresql/12/main/pg_hba.conf; then
    echo "host all all 0.0.0.0/0 scram-sha-256" | sudo tee -a /etc/postgresql/12/main/pg_hba.conf
fi

# Reload PostgreSQL to apply the new configuration
sudo service postgresql reload

echo "PostgreSQL databases 'quackfs' and 'quackfs_test' are ready and authentication uses SCRAM-SHA-256."

# Show PostgreSQL status
echo "PostgreSQL is running and ready to use."
