/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package sql

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

type dmDSN struct {
	endpoint string
	schema   string
}

// parseDMDSN supports the direct host:port DSN form. Service groups and custom
// dialers are intentionally rejected because their resolved RM identity cannot
// be derived from the DSN alone.
func parseDMDSN(dsn string) (*dmDSN, error) {
	parsed, err := url.Parse(dsn)
	if err != nil || !strings.EqualFold(parsed.Scheme, "dm") || parsed.Opaque != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("parse DM DSN: expected dm://user:password@host:port[/schema]")
	}

	host := parsed.Hostname()
	port := parsed.Port()
	portNumber, portErr := strconv.Atoi(port)
	if host == "" || portErr != nil || portNumber < 1 || portNumber > 65535 {
		return nil, fmt.Errorf("parse DM DSN: direct endpoint must include a valid host and port")
	}

	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("parse DM DSN: invalid query parameters")
	}
	for key, values := range query {
		switch strings.ToLower(key) {
		case "dialname", "addressremap":
			for _, value := range values {
				if value != "" {
					return nil, fmt.Errorf("parse DM DSN: custom endpoint routing is unsupported")
				}
			}
		case "doswitch", "rwseparate":
			for _, value := range values {
				if value != "" && value != "0" {
					return nil, fmt.Errorf("parse DM DSN: endpoint switching and read/write routing are unsupported")
				}
			}
		}
		for _, value := range values {
			if strings.HasPrefix(value, "(") && strings.HasSuffix(value, ")") {
				return nil, fmt.Errorf("parse DM DSN: endpoint groups are unsupported")
			}
		}
	}

	if parsed.Path != "" && parsed.Path != "/" && strings.Contains(strings.TrimPrefix(parsed.Path, "/"), "/") {
		return nil, fmt.Errorf("parse DM DSN: schema must be a single path segment")
	}

	if parsedIP := net.ParseIP(host); parsedIP != nil {
		host = parsedIP.String()
	} else {
		host = strings.ToLower(host)
	}

	return &dmDSN{
		endpoint: net.JoinHostPort(host, strconv.Itoa(portNumber)),
		schema:   strings.TrimPrefix(parsed.Path, "/"),
	}, nil
}

func parseDMDBName(dsn string) (string, error) {
	parsed, err := parseDMDSN(dsn)
	if err != nil {
		return "", err
	}
	return parsed.schema, nil
}

func parseDMResourceID(dsn string) (string, error) {
	parsed, err := parseDMDSN(dsn)
	if err != nil {
		return "", err
	}
	return "dm://" + parsed.endpoint, nil
}
