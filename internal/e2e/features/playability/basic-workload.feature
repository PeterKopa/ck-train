Feature: Play basic-workload

  @paired-playability
  Scenario Outline: Create a deployment and service through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    And only these checks pass after Start:
      | check ID         |
      | namespace-exists |
    When I run these kubectl commands:
      | command |
      | kubectl create deployment web --image=nginx:1.27 --replicas=3 --port=80 -n {{namespace}} |
      | kubectl patch deployment web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"web"}]' |
      | kubectl expose deployment web --name=web --port=80 --target-port=80 -n {{namespace}} |
    Then verification eventually passes all challenge checks

    Examples:
      | channel |
      | CLI     |
      | GUI     |
