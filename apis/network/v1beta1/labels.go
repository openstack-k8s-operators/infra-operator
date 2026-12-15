/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta1

// Label keys used by API objects and controllers.
const (
	// PredictableIPLabel is the label used to mark pods with predictable IP addresses
	// that should be advertised via BGP. The value becomes an advertised BGP prefix
	// as-is, so it is only read from pods in a namespace the operator is configured
	// to allow BGPConfigurations in, and only when it parses as an IP address
	// (CVE-2026-133354).
	PredictableIPLabel = "predictableip"
)
